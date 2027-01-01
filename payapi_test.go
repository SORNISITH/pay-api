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
	"slices"
	"strings"
	"sync"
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
	db       *sql.DB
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
	a.db = db
	m := New(Config{
		Router: a.router, Auth: headerAuth{}, DB: db, ReturnURL: "https://app.example.com/account",
		Provider: Stripe{Key: "sk_test_x", WebhookSecret: "whsec_x", API: stripe.URL},
		Products: map[string]Product{"pro": {Price: "price_1", Subscription: true}, "book": {Price: "price_2"}, "team": {Price: "price_3", Subscription: true}},
		OnChange: func(_ context.Context, p Payment) error { return a.onChange(p) },
	})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	for _, product := range []string{"pro", "book", "team"} {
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

func TestChangePlan(t *testing.T) {
	a := newApp(t)
	a.event("checkout.session.completed", 100, proPaid)
	if w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"team"}`); w.Code != 409 {
		t.Fatalf("a second plan = %d", w.Code)
	}
	if w := a.do("POST", "/api/pay/checkout", "ann", `{"product":"book"}`); w.Code != 200 {
		t.Fatalf("one-time product = %d", w.Code)
	}
	price := func(id string) string {
		return strings.TrimSuffix(sub("active"), "}") + `,"items":{"data":[{"price":{"id":"` + id + `"}}]}}`
	}
	a.event("customer.subscription.updated", 200, price("price_3"))
	a.want("/team", "ann", 200)
	a.want("/pro", "ann", 402)
	a.event("customer.subscription.updated", 300, price("price_old"))
	a.want("/team", "ann", 200)
	a.event("customer.subscription.updated", 400, price("price_1"))
	a.want("/pro", "ann", 200)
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

func TestSecondSubscriptionIsCancelled(t *testing.T) {
	a := newApp(t)
	var calls []string
	down, status := true, map[string]string{}
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(500)
			return
		}
		if calls = append(calls, r.Method+" "+r.URL.Path); r.Method == "DELETE" {
			status[r.URL.Path] = "canceled"
		}
		fmt.Fprintf(w, `{"status":%q}`, status[r.URL.Path])
	}))
	defer stripe.Close()
	changed := 0
	products := map[string]Product{"pro": {Price: "price_1", Subscription: true}, "team": {Price: "price_3", Subscription: true}, "book": {Price: "price_2"}}
	open := func(many bool) *Module {
		m := New(Config{Router: gin.New(), Auth: headerAuth{}, DB: a.db, ReturnURL: "https://app.example.com/", DisableUI: true, Products: products, ManySubscriptions: many,
			Provider: Stripe{Key: "x", WebhookSecret: "x", API: stripe.URL}, OnChange: func(context.Context, Payment) error { changed++; return nil }})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open(false)
	apply := func(m *Module, ref, user, product string) error {
		return m.apply(t.Context(), Event{Ref: ref, UserID: user, Product: product, Status: Active, At: 5})
	}
	want := func(user, list string) {
		t.Helper()
		all, err := m.Payments(t.Context(), user)
		var got []string
		for _, p := range all {
			got = append(got, p.Ref+" "+string(p.Status))
		}
		slices.Sort(got)
		if text := strings.Join(got, ", "); err != nil || text != list {
			t.Errorf("%s has %q, want %q, %v", user, text, list, err)
		}
	}
	if err := errors.Join(apply(m, "sub_1", "ann", "pro"), apply(m, "pi_1", "ann", "book"), apply(m, "pi_2", "ann", "book")); err != nil {
		t.Fatal(err)
	}
	if apply(m, "sub_2", "ann", "pro") == nil {
		t.Error("Stripe is away: the webhook must come again")
	}
	want("ann", "pi_1 active, pi_2 active, sub_1 active")
	down = false
	for range 2 {
		if err := errors.Join(apply(m, "sub_2", "ann", "pro"), apply(m, "sub_3", "ann", "team"), apply(m, "sub_1", "ann", "pro")); err != nil {
			t.Fatal(err)
		}
	}
	want("ann", "pi_1 active, pi_2 active, sub_1 active, sub_2 ended, sub_3 ended")
	if got := strings.Join(calls, ", "); got != "GET /v1/subscriptions/sub_2, DELETE /v1/subscriptions/sub_2, GET /v1/subscriptions/sub_3, DELETE /v1/subscriptions/sub_3" {
		t.Error(got)
	}
	if changed != 5 { // sub_1 three times, two books
		t.Error("OnChange ran ", changed, " times")
	}
	m = open(true)
	if err := errors.Join(apply(m, "sub_4", "bob", "pro"), apply(m, "sub_5", "bob", "team"), apply(m, "sub_6", "bob", "team")); err != nil {
		t.Fatal(err)
	}
	want("bob", "sub_4 active, sub_5 active, sub_6 ended")
}

func TestTwoSubscriptionsAtOnce(t *testing.T) {
	a := newApp(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"canceled"}`) }))
	defer provider.Close()
	m := New(Config{Router: gin.New(), Auth: headerAuth{}, DB: a.db, ReturnURL: "https://app.example.com/", DisableUI: true,
		Products: map[string]Product{"pro": {Price: "price_1", Subscription: true}}, Provider: Stripe{Key: "x", WebhookSecret: "x", API: provider.URL}})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	for round := range 20 {
		user, start := fmt.Sprint("user", round), make(chan struct{})
		var all sync.WaitGroup
		for n := range 4 {
			all.Go(func() {
				<-start
				event := Event{Ref: fmt.Sprintf("sub_%d_%d", round, n), UserID: user, Product: "pro", Status: Active, At: 5}
				for try := 0; m.apply(t.Context(), event) != nil && try < 500; try++ { // the provider sends it again
					time.Sleep(time.Millisecond)
				}
			})
		}
		close(start)
		all.Wait()
		payments, err := m.Payments(t.Context(), user)
		active := 0
		for _, p := range payments {
			if p.Status == Active {
				active++
			}
		}
		if err != nil || len(payments) != 4 || active != 1 {
			t.Fatalf("%s: %d payments, %d active, want 4 and 1, %v", user, len(payments), active, err)
		}
	}
}

func TestDeleteUserCancels(t *testing.T) {
	a := newApp(t)
	var calls []string
	status := "active"
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == "DELETE" {
			status = "canceled"
		}
		fmt.Fprintf(w, `{"id":"sub_9","status":%q}`, status)
	}))
	defer stripe.Close()
	m := New(Config{Router: gin.New(), Auth: headerAuth{}, DB: a.db, ReturnURL: "https://app.example.com/", DisableUI: true, Provider: Stripe{Key: "x", WebhookSecret: "x", API: stripe.URL}})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{{Ref: "sub_9", UserID: "ann", Product: "pro", Status: Paused, At: 5}, {Ref: "pi_9", UserID: "ann", Product: "book", Status: Active, At: 5}, {Ref: "sub_8", UserID: "bob", Product: "pro", Status: Active, At: 5}} {
		if err := m.apply(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := m.DeleteUser(t.Context(), "ann"); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(calls, ", "); got != "GET /v1/subscriptions/sub_9, DELETE /v1/subscriptions/sub_9" {
		t.Error(got)
	}
	a.want("/pro", "ann", 402)
	a.want("/book", "ann", 200)
	a.want("/pro", "bob", 200)
	stripe.Close()
	if m.DeleteUser(t.Context(), "bob") == nil {
		t.Error("no error when Stripe is away: the user would pay for ever")
	}
}

func TestDispute(t *testing.T) {
	for end, code := range map[string]int{"won": 200, "lost": 402} {
		a := newApp(t)
		a.event("checkout.session.async_payment_succeeded", 200, strings.Replace(bookSlow, "unpaid", "paid", 1))
		a.event("charge.dispute.created", 300, `{"id":"dp_1","payment_intent":"pi_1","status":"warning_needs_response"}`)
		a.want("/book", "ann", 200) // only a question, the money is still here
		a.event("charge.dispute.created", 400, `{"id":"dp_1","payment_intent":"pi_1","status":"needs_response"}`)
		a.want("/book", "ann", 402)
		a.event("charge.dispute.closed", 500, `{"id":"dp_1","payment_intent":"pi_1","status":"`+end+`"}`)
		a.want("/book", "ann", code)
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

type ownUI struct{}

func (ownUI) Mount(router gin.IRouter, config FrontendConfig) error {
	router.GET("/mine", func(c *gin.Context) { c.String(200, "own "+config.API) })
	return nil
}

func TestUI(t *testing.T) {
	get := func(ui Frontend, off bool, path string) (int, string) {
		r := gin.New()
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ui.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := New(Config{Router: r, Auth: headerAuth{}, DB: db, ReturnURL: "https://app.example.com/", Provider: Stripe{Key: "k", WebhookSecret: "w"}, UI: ui, DisableUI: off, Products: map[string]Product{"pro": {Price: "p", Title: "Big plan", PriceText: "$9"}}}).Init(); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code, w.Body.String()
	}
	if code, page := get(nil, false, "/api/pay/ui"); code != 200 || !strings.Contains(page, "Big plan") || !strings.Contains(page, `data-api="/api/pay"`) {
		t.Error("default page", code, page)
	}
	if _, page := get(ownUI{}, false, "/mine"); page != "own /api/pay" {
		t.Error("own page", page)
	}
	if code, page := get(nil, true, "/api/pay/ui"); strings.Contains(page, "<html") || code != 404 {
		t.Error("the page is not off", code)
	}
}

func TestUIInGroup(t *testing.T) {
	r := gin.New()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "group.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := New(Config{Router: r.Group("/v1"), Auth: headerAuth{}, DB: db, Prefix: "/x/", ReturnURL: "https://app.example.com/", Provider: Stripe{Key: "k", WebhookSecret: "w"}, Products: map[string]Product{"pro": {Price: "p"}}}).Init(); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/v1/x/ui": `data-api="/v1/x"`, "/v1/x/ui/page.js": "fetch"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) || strings.HasSuffix(path, "/ui") && !strings.Contains(w.Body.String(), `src="/v1/x/ui/page.js"`) {
			t.Error(path, w.Code, w.Body)
		}
	}
}
