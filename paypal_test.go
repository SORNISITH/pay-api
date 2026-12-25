package payapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
)

type fakePayPal struct {
	*app
	mu        sync.Mutex
	module    *Module
	changes   int
	sent      map[string]any
	custom    string
	amount    string
	order     string
	capture   string
	sub       string
	plan      string
	captured  int
	declined  bool
	server    *httptest.Server
	requestID string
}

func (f *fakePayPal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/v1/oauth2/token" {
		if id, secret, _ := r.BasicAuth(); id != "id_x" || secret != "secret_x" || r.FormValue("grant_type") != "client_credentials" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		io.WriteString(w, `{"access_token":"token_x"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer token_x" {
		w.WriteHeader(401)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /v2/checkout/orders", "POST /v1/billing/subscriptions":
		f.sent = nil
		_ = json.NewDecoder(r.Body).Decode(&f.sent)
		rel := "approve"
		if units, ok := f.sent["purchase_units"].([]any); ok {
			unit := units[0].(map[string]any)
			f.custom, f.amount, rel = unit["custom_id"].(string), unit["amount"].(map[string]any)["value"].(string), "payer-action"
		} else {
			f.custom, f.plan = f.sent["custom_id"].(string), f.sent["plan_id"].(string)
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"id":"ORDER1","links":[{"rel":"self","href":"https://api.example.com"},{"rel":%q,"href":"https://paypal.example.com/pay"}]}`, rel)
	case "GET /v2/checkout/orders/ORDER1":
		captures := ""
		if f.captured > 0 {
			captures = `{"id":"CAP1","status":"COMPLETED"}`
		}
		fmt.Fprintf(w, `{"status":%q,"purchase_units":[{"custom_id":%q,"amount":{"currency_code":"USD","value":%q},"payments":{"captures":[%s]}}]}`, f.order, f.custom, f.amount, captures)
	case "POST /v2/checkout/orders/ORDER1/capture":
		f.requestID = r.Header.Get("PayPal-Request-Id")
		if f.declined || f.captured > 0 {
			w.WriteHeader(422)
			io.WriteString(w, `{"name":"UNPROCESSABLE_ENTITY","details":[{"issue":"INSTRUMENT_DECLINED"}]}`)
			return
		}
		f.captured++
		f.order, f.capture = "COMPLETED", "COMPLETED"
		w.WriteHeader(201)
		io.WriteString(w, `{}`)
	case "GET /v2/payments/captures/CAP1":
		fmt.Fprintf(w, `{"id":"CAP1","status":%q,"custom_id":%q,"amount":{"currency_code":"USD","value":%q},"update_time":"2026-12-24T10:00:00Z"}`, f.capture, f.custom, f.amount)
	case "GET /v1/billing/subscriptions/I-SUB1":
		fmt.Fprintf(w, `{"id":"I-SUB1","status":%q,"plan_id":%q,"custom_id":%q,"status_update_time":"2026-12-24T10:00:00Z","subscriber":{"payer_id":"PAYER1"}}`, f.sub, f.plan, f.custom)
	case "POST /v1/billing/subscriptions/I-SUB1/cancel":
		if f.sub != "ACTIVE" {
			w.WriteHeader(422)
			return
		}
		f.sub = "CANCELLED"
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"name":"RESOURCE_NOT_FOUND"}`)
	}
}

func newPayPal(t *testing.T) *fakePayPal {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &fakePayPal{app: &app{t: t, router: gin.New()}, order: "PAYER_ACTION_REQUIRED"}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "pay.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.module = New(Config{
		Router: f.router, Auth: headerAuth{}, DB: db, ReturnURL: "https://app.example.com/billing",
		Provider: PayPal{ClientID: "id_x", Secret: "secret_x", API: f.server.URL},
		Products: map[string]Product{"book": {Price: "9.9 USD"}, "pro": {Price: "P-PRO", Subscription: true}, "team": {Price: "P-TEAM", Subscription: true}},
		OnChange: func(context.Context, Payment) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.changes++
			return nil
		},
	})
	if err := f.module.Init(); err != nil {
		t.Fatal(err)
	}
	for _, product := range []string{"book", "pro", "team"} {
		f.router.GET("/"+product, f.module.Require(product), func(c *gin.Context) { c.Status(200) })
	}
	return f
}

func (f *fakePayPal) buy(product string) {
	f.t.Helper()
	if w := f.do("POST", "/api/pay/checkout", "ann", `{"product":"`+product+`"}`); w.Code != 200 || !strings.Contains(w.Body.String(), "https://paypal.example.com/pay") {
		f.t.Fatal(w.Code, w.Body)
	}
}

func (f *fakePayPal) back(query string) {
	f.t.Helper()
	if w := f.do("GET", "/api/pay/paypal/return?"+query, "", ""); w.Code != 303 || w.Header().Get("Location") != "https://app.example.com/billing" {
		f.t.Fatal(w.Code, w.Header())
	}
}

func (f *fakePayPal) hook(kind, resource string) int {
	return f.do("POST", "/api/pay/webhook", "", fmt.Sprintf(`{"event_type":%q,"resource":%s}`, kind, resource)).Code
}

func TestPayPalOrder(t *testing.T) {
	f := newPayPal(t)
	f.buy("book")
	if text := fmt.Sprint(f.sent); !strings.Contains(text, "https://app.example.com/api/pay/paypal/return") || !strings.Contains(text, "intent:CAPTURE") || !strings.Contains(text, "value:9.9") {
		t.Fatal(text)
	}
	f.amount = "9.90" // PayPal writes two digits
	f.back("token=ORDER1")
	if f.captured != 0 {
		t.Fatal("money taken before the buyer said yes")
	}
	f.order, f.declined = "APPROVED", true
	f.back("token=ORDER1&PayerID=X")
	f.want("/book", "ann", 402)
	f.declined = false
	f.back("token=ORDER1&PayerID=X")
	f.back("token=ORDER1&PayerID=X")
	f.want("/book", "ann", 200)
	f.want("/book", "bob", 402)
	if f.changes != 1 || f.captured != 1 || f.requestID != "ORDER1/capture" {
		t.Fatal(f.changes, f.captured, f.requestID)
	}
	refund := `{"id":"REF1","links":[{"rel":"self","href":"https://x/v2/payments/refunds/REF1"},{"rel":"up","href":"https://x/v2/payments/captures/CAP1"}]}`
	f.capture = "PARTIALLY_REFUNDED"
	if code := f.hook("PAYMENT.CAPTURE.REFUNDED", refund); code != 200 {
		t.Fatal(code)
	}
	f.want("/book", "ann", 200)
	f.capture = "REFUNDED"
	f.hook("PAYMENT.CAPTURE.REFUNDED", refund)
	f.want("/book", "ann", 402)
}

func TestPayPalClosedBrowser(t *testing.T) {
	f := newPayPal(t)
	f.buy("book")
	f.order = "APPROVED"
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() { f.hook("CHECKOUT.ORDER.APPROVED", `{"id":"ORDER1"}`) })
	}
	all.Wait()
	f.want("/book", "ann", 200)
	if f.captured != 1 {
		t.Fatal(f.captured)
	}
}

func TestPayPalSubscription(t *testing.T) {
	f := newPayPal(t)
	f.buy("pro")
	f.sub = "APPROVAL_PENDING"
	f.back("subscription_id=I-SUB1&token=ORDER1")
	f.want("/pro", "ann", 402)
	f.sub = "ACTIVE"
	f.back("subscription_id=I-SUB1&token=ORDER1")
	f.want("/pro", "ann", 200)
	if w := f.do("POST", "/api/pay/checkout", "ann", `{"product":"team"}`); w.Code != 409 {
		t.Fatal("second subscription", w.Code)
	}
	if w := f.do("POST", "/api/pay/portal", "ann", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "paypal.com/myaccount/autopay") {
		t.Fatal(w.Code, w.Body)
	}
	f.custom = "" // for example a new Secret: the saved user still counts
	for _, step := range []struct {
		status string
		code   int
	}{{"SUSPENDED", 402}, {"ACTIVE", 200}, {"CANCELLED", 402}, {"ACTIVE", 402}} {
		f.sub = step.status
		if code := f.hook("BILLING.SUBSCRIPTION.UPDATED", `{"id":"I-SUB1"}`); code != 200 {
			t.Fatal(step, code)
		}
		f.want("/pro", "ann", step.code)
	}
}

func TestPayPalTricks(t *testing.T) {
	f := newPayPal(t)
	f.buy("book")
	good := f.custom
	f.order = "APPROVED"
	for name, change := range map[string]func(){
		"cheap order": func() { f.amount = "0.01" },
		"other user":  func() { f.custom = strings.Replace(good, "ann", "bob", 1) },
		"no order":    func() { f.custom = "" },
	} {
		f.custom, f.amount = good, "9.90"
		change()
		if f.hook("CHECKOUT.ORDER.APPROVED", `{"id":"ORDER1"}`) != 400 || f.captured != 0 {
			t.Errorf("%s works", name)
		}
	}
	f.capture, f.amount = "COMPLETED", "0.01"
	f.hook("PAYMENT.CAPTURE.COMPLETED", `{"id":"CAP1"}`)
	f.want("/book", "ann", 402)
	f.sub, f.plan, f.custom = "ACTIVE", "P-CHEAP", (PayPal{Secret: "secret_x"}).seal("ann", "pro", "P-PRO")
	f.hook("BILLING.SUBSCRIPTION.ACTIVATED", `{"id":"I-SUB1"}`)
	f.want("/pro", "ann", 402)
	for _, id := range []string{"", "../../v1/x", "ORDER1/capture", "a?b"} {
		if code := f.hook("PAYMENT.CAPTURE.COMPLETED", fmt.Sprintf(`{"id":%q}`, id)); code != 400 {
			t.Errorf("ID %q = %d", id, code)
		}
	}
	if code := f.hook("INVOICING.INVOICE.PAID", `{"id":"x"}`); code != 200 {
		t.Error("other event", code)
	}
}

func TestPayPalWrongConfig(t *testing.T) {
	if (PayPal{ClientID: "x"}).Check() == nil {
		t.Error("no Secret works")
	}
	f := newPayPal(t)
	for _, product := range []Product{{Price: "9.999 USD"}, {Price: "0 USD"}, {Price: "40000 KHR"}, {Price: "P-1"}, {Price: "9 USD", Subscription: true}} {
		c := f.module.config
		c.Router, c.Products = gin.New(), map[string]Product{"x": product}
		if New(c).Init() == nil {
			t.Errorf("%+v works", product)
		}
	}
	if _, err := (PayPal{ClientID: "id_x", Secret: "bad", API: f.server.URL}).Checkout(context.Background(), Checkout{Product: Product{Price: "1 USD"}}); err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Error(err)
	}
}

func TestPayPalSandbox(t *testing.T) {
	p := PayPalFromEnv()
	if p.Check() != nil || !p.Sandbox {
		t.Skip("set PAYPAL_CLIENT_ID, PAYPAL_SECRET and PAYPAL_SANDBOX=true")
	}
	link, err := p.Checkout(context.Background(), Checkout{UserID: "ann", Name: "book", Product: Product{Price: "1.00 USD"}, ReturnURL: "https://app.example.com/billing", API: "https://app.example.com/api/pay"})
	if err != nil || !strings.HasPrefix(link, "https://www.sandbox.paypal.com/") {
		t.Fatal(link, err)
	}
}

func TestPayPalDeleteUserCancels(t *testing.T) {
	f := newPayPal(t)
	f.sub, f.plan = "ACTIVE", "P-PRO"
	if err := f.module.apply(t.Context(), Event{Ref: "I-SUB1", UserID: "ann", Product: "pro", Status: Active, At: 5}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.module.DeleteUser(t.Context(), "ann"); err != nil {
			t.Fatal(err)
		}
	}
	if f.sub != "CANCELLED" {
		t.Error(f.sub)
	}
}
