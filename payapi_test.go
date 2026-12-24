package payapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

type headerAuth struct{}

func (headerAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id, Email: id + "@example.com"}, id != ""
}
func (headerAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }
func (a headerAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

type app struct {
	t        *testing.T
	router   *gin.Engine
	sent     url.Values
	onChange func(Payment) error
}

func newApp(t *testing.T) *app {
	t.Helper()
	gin.SetMode(gin.TestMode)
	a := &app{t: t, router: gin.New(), onChange: func(Payment) error { return nil }}
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.sent = r.PostForm
		if r.Header.Get("Authorization") != "Bearer sk_test_x" {
			w.WriteHeader(401)
		}
		fmt.Fprintf(w, `{"url":"https://pay.example.com%s"}`, r.URL.Path)
	}))
	t.Cleanup(stripe.Close)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "pay.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := New(Config{
		Router: a.router, Auth: headerAuth{}, DB: db, ReturnURL: "https://app.example.com/account",
		Provider: Stripe{Key: "sk_test_x", WebhookSecret: "whsec_x", API: stripe.URL},
		Products: map[string]Product{"pro": {Price: "price_1", Subscription: true}, "book": {Price: "price_2"}},
		OnChange: func(_ context.Context, p Payment) error { return a.onChange(p) },
	})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	for _, product := range []string{"pro", "book"} {
		a.router.GET("/"+product, m.Require(product), func(c *gin.Context) { c.Status(200) })
	}
	return a
}

func (a *app) do(method, path, user, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, r)
	return w
}

func sign(secret, body string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

func (a *app) event(kind string, created int, object string) int {
	body := fmt.Sprintf(`{"type":%q,"created":%d,"data":{"object":%s}}`, kind, created, object)
	r := httptest.NewRequest("POST", "/api/pay/webhook", strings.NewReader(body))
	r.Header.Set("Stripe-Signature", sign("whsec_x", body, time.Now()))
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, r)
	return w.Code
}

func (a *app) want(path, user string, code int) {
	a.t.Helper()
	if w := a.do("GET", path, user, ""); w.Code != code {
		a.t.Fatalf("%s as %q = %d, want %d", path, user, w.Code, code)
	}
}

const (
	proPaid  = `{"id":"cs_1","mode":"subscription","payment_status":"paid","client_reference_id":"ann","customer":"cus_1","subscription":"sub_1","payment_intent":null,"metadata":{"product":"pro"}}`
	bookSlow = `{"id":"cs_2","mode":"payment","payment_status":"unpaid","client_reference_id":"ann","customer":"cus_1","payment_intent":{"id":"pi_1"},"metadata":{"product":"book"}}`
)

func sub(status string) string {
	return fmt.Sprintf(`{"id":"sub_1","status":%q,"customer":"cus_1","metadata":{"user_id":"ann","product":"pro"}}`, status)
}

func TestSubscription(t *testing.T) {
	a := newApp(t)
	a.want("/pro", "", 401)
	a.want("/pro", "ann", 402)
	w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"pro"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/v1/checkout/sessions") || a.sent.Get("mode") != "subscription" ||
		a.sent.Get("line_items[0][price]") != "price_1" || a.sent.Get("subscription_data[metadata][user_id]") != "ann" || a.sent.Has("customer_creation") {
		t.Fatal(w.Code, w.Body, a.sent)
	}
	a.want("/pro", "ann", 402)
	if w := a.do("POST", "/api/pay/portal", "ann", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	a.event("checkout.session.completed", 100, proPaid)
	a.want("/pro", "ann", 200)
	a.want("/pro", "bob", 402)
	a.want("/book", "ann", 402)
	if w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"pro"}`); w.Code != 409 {
		t.Fatalf("second subscription = %d", w.Code)
	}
	if w := a.do("POST", "/api/pay/portal", "ann", ""); w.Code != 200 || a.sent.Get("customer") != "cus_1" {
		t.Fatal(w.Code, a.sent)
	}
	a.event("customer.subscription.updated", 200, sub("unpaid"))
	a.want("/pro", "ann", 402)
	a.event("customer.subscription.updated", 150, sub("active")) // old news
	a.want("/pro", "ann", 402)
	a.event("customer.subscription.updated", 300, sub("active"))
	a.want("/pro", "ann", 200)
	a.event("customer.subscription.deleted", 400, sub("canceled"))
	a.want("/pro", "ann", 402)
	a.event("customer.subscription.updated", 500, sub("active"))
	a.want("/pro", "ann", 402)
	if w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"pro"}`); w.Code != 200 {
		t.Fatalf("buy again = %d", w.Code)
	}
	if a.sent.Get("customer") != "cus_1" || a.sent.Has("customer_email") {
		t.Fatalf("a second customer is created: %v", a.sent)
	}
}

func TestEndBeforeStart(t *testing.T) {
	a := newApp(t)
	a.event("customer.subscription.deleted", 200, sub("canceled"))
	a.event("checkout.session.completed", 100, proPaid)
	a.want("/pro", "ann", 402)
}

func TestSlowPaymentAndRefund(t *testing.T) {
	a := newApp(t)
	a.event("checkout.session.completed", 100, bookSlow)
	a.want("/book", "ann", 402)
	a.event("checkout.session.async_payment_succeeded", 200, strings.Replace(bookSlow, "unpaid", "paid", 1))
	a.want("/book", "ann", 200)
	a.event("charge.refunded", 300, `{"id":"ch_1","payment_intent":"pi_1","refunded":false}`)
	a.want("/book", "ann", 200)
	a.event("charge.refunded", 400, `{"id":"ch_1","payment_intent":"pi_1","refunded":true}`)
	a.want("/book", "ann", 402)
	for _, other := range []string{"charge.refunded", "invoice.paid"} {
		if code := a.event(other, 500, `{"id":"x","payment_intent":"pi_other","refunded":true}`); code != 200 {
			t.Fatalf("%s = %d", other, code)
		}
	}
}

func TestOnChangeErrorIsSentAgain(t *testing.T) {
	a := newApp(t)
	runs := 0
	a.onChange = func(p Payment) error {
		if runs++; runs == 1 {
			return errors.New("mail server down")
		}
		if p.UserID != "ann" || p.Product != "pro" {
			t.Errorf("%+v", p)
		}
		return nil
	}
	if code := a.event("checkout.session.completed", 100, proPaid); code != 500 {
		t.Fatalf("first = %d", code)
	}
	if code := a.event("checkout.session.completed", 100, proPaid); code != 200 || runs != 2 {
		t.Fatalf("second = %d, runs %d", code, runs)
	}
}

func TestFakeWebhooks(t *testing.T) {
	a := newApp(t)
	body := `{"type":"checkout.session.completed","created":100,"data":{"object":` + proPaid + `}}`
	now := time.Now()
	for name, signature := range map[string]string{
		"none": "", "wrong secret": sign("other", body, now), "other body": sign("whsec_x", "{}", now),
		"old": sign("whsec_x", body, now.Add(-6*time.Minute)), "only time": fmt.Sprintf("t=%d", now.Unix()),
	} {
		r := httptest.NewRequest("POST", "/api/pay/webhook", strings.NewReader(body))
		r.Header.Set("Stripe-Signature", signature)
		w := httptest.NewRecorder()
		a.router.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Errorf("%s = %d, want 400", name, w.Code)
		}
	}
	a.want("/pro", "ann", 402)
}

func TestWrongConfig(t *testing.T) {
	a := newApp(t)
	if New(Config{}).Init() == nil || (Stripe{Key: "x"}).Check() == nil {
		t.Fatal("wrong Config works")
	}
	if w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"nope"}`); w.Code != 400 {
		t.Fatal(w.Code)
	}
}
