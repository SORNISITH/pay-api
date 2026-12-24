package payapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func payWayMAC(parts ...string) string {
	mac := hmac.New(sha512.New, []byte("key_x"))
	io.WriteString(mac, strings.Join(parts, ""))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type fakePayWay struct {
	*app
	answer  string
	module  *Module
	changes []Payment
}

func newPayWay(t *testing.T) *fakePayWay {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &fakePayWay{app: &app{t: t, router: gin.New()}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.URL.Path != "/api/payment-gateway/v1/payments/check-transaction-2" || in["hash"] != payWayMAC(in["req_time"], "shop", in["tran_id"]) {
			io.WriteString(w, `{"status":{"code":5,"message":"Invalid hash"}}`)
			return
		}
		io.WriteString(w, f.answer)
	}))
	t.Cleanup(server.Close)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "pay.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.module = New(Config{
		Router: f.router.Group("/v1"), Auth: headerAuth{}, DB: db, ReturnURL: "https://app.example.com/billing",
		Provider: PayWay{MerchantID: "shop", Key: "key_x", API: server.URL},
		Products: map[string]Product{"book": {Price: "19.00 USD"}, "khmer": {Price: "40000 KHR"}},
		OnChange: func(_ context.Context, p Payment) error { f.changes = append(f.changes, p); return nil },
	})
	if err := f.module.Init(); err != nil {
		t.Fatal(err)
	}
	for _, product := range []string{"book", "khmer"} {
		f.router.GET("/"+product, f.module.Require(product), func(c *gin.Context) { c.Status(200) })
	}
	return f
}

func (f *fakePayWay) buy(product string) url.Values {
	f.t.Helper()
	w := f.do("POST", "/v1/api/pay/checkout", "ann", `{"product":"`+product+`"}`)
	var out struct{ URL string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	page, ok := strings.CutPrefix(out.URL, "https://app.example.com")
	if w.Code != 200 || !ok {
		f.t.Fatal(w.Code, w.Body)
	}
	if w := f.do("GET", page, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "/payments/purchase") {
		f.t.Fatal(w.Code, w.Body)
	}
	u, _ := url.Parse(page)
	return u.Query()
}

func (f *fakePayWay) callback(form url.Values) int {
	body, _ := json.Marshal(map[string]any{"tran_id": form.Get("tran_id"), "status": "0", "return_params": form.Get("return_params"), "payment_amount": 19})
	return f.do("POST", "/v1/api/pay/webhook", "", string(body)).Code
}

func paidAnswer(status string, original, total, paid float64, currency string, refunded float64) string {
	return fmt.Sprintf(`{"data":{"payment_status":%q,"original_amount":%v,"discount_amount":%v,"total_amount":%v,"payment_amount":%v,"payment_currency":%q,"refund_amount":%v},"status":{"code":"00","message":"Success!"}}`,
		status, original, original-total, total, paid, currency, refunded)
}

func TestPayWay(t *testing.T) {
	f := newPayWay(t)
	form := f.buy("book")
	back, _ := base64.StdEncoding.DecodeString(form.Get("return_url"))
	if string(back) != "https://app.example.com/v1/api/pay/webhook" || form.Get("amount") != "19.00" || form.Get("currency") != "USD" || len(form.Get("tran_id")) != 20 {
		t.Fatal(string(back), form)
	}
	want := payWayMAC(form.Get("req_time"), "shop", form.Get("tran_id"), "19.00", form.Get("return_url"), form.Get("cancel_url"),
		form.Get("continue_success_url"), "USD", form.Get("return_params"), "60", "1")
	if form.Get("hash") != want {
		t.Fatal("wrong hash")
	}
	for _, status := range []string{"PENDING", "DECLINED", "CANCELLED", "PRE-AUTH"} {
		f.answer = paidAnswer(status, 19, 19, 19, "USD", 0)
		if code := f.callback(form); code != 400 {
			t.Errorf("%s = %d", status, code)
		}
	}
	f.want("/book", "ann", 402)
	f.answer = paidAnswer("APPROVED", 19, 19, 19, "USD", 0)
	if code := f.callback(form); code != 200 {
		t.Fatal(code)
	}
	f.want("/book", "ann", 200)
	f.want("/book", "bob", 402)
	f.want("/khmer", "ann", 402)
	f.answer = paidAnswer("REFUNDED", 19, 19, 19, "USD", 5)
	f.callback(form)
	f.want("/book", "ann", 200)
	f.answer = paidAnswer("REFUNDED", 19, 19, 19, "USD", 19)
	f.callback(form)
	f.want("/book", "ann", 402)
}

func TestPayWayReturnWithoutWebhook(t *testing.T) {
	f := newPayWay(t)
	form := f.buy("khmer")
	u, _ := url.Parse(form.Get("continue_success_url"))
	visit := func(path string) {
		t.Helper()
		if w := f.do("GET", path, "", ""); w.Code != 303 || w.Header().Get("Location") != "https://app.example.com/billing" {
			t.Fatal(w.Code, w.Header())
		}
	}
	f.answer = paidAnswer("PENDING", 40000, 40000, 0, "KHR", 0)
	visit(u.RequestURI())
	f.want("/khmer", "ann", 402)
	f.answer = paidAnswer("APPROVED", 40000, 36000, 9, "USD", 0) // discount, paid from a USD account
	visit(u.Path + "?tran_id=" + form.Get("tran_id") + "&order=fake.fake")
	f.want("/khmer", "ann", 402)
	visit(u.RequestURI())
	visit(u.RequestURI())
	f.want("/khmer", "ann", 200)
	if len(f.changes) != 1 {
		t.Fatalf("OnChange ran %d times", len(f.changes))
	}
}

func TestPayWayTricks(t *testing.T) {
	f := newPayWay(t)
	form := f.buy("book")
	moved := url.Values{}
	for name := range form {
		moved.Set(name, form.Get(name))
	}
	moved.Set("amount", "1")
	moved.Set("items", "9.00")
	if (PayWay{Key: "key_x"}).formHash(moved) != form.Get("hash") {
		t.Fatal("the hash has separators now, the amount check can be simpler")
	}
	for name, answer := range map[string]string{
		"digits moved":     paidAnswer("APPROVED", 1, 1, 1, "USD", 0),
		"currency moved":   paidAnswer("APPROVED", 19, 19, 19, "KHR", 0),
		"unknown currency": paidAnswer("APPROVED", 19, 19, 19, "THB", 0),
		"no amount":        `{"data":{"payment_status":"APPROVED"},"status":{"code":"00"}}`,
		"not found":        `{"status":{"code":6,"message":"tran_id not found"}}`,
	} {
		if f.answer = answer; f.callback(form) != 400 {
			t.Errorf("%s works", name)
		}
	}
	f.answer = paidAnswer("APPROVED", 19, 19, 19, "USD", 0)
	other := f.buy("khmer")
	other.Set("tran_id", form.Get("tran_id"))
	if f.callback(other) != 400 {
		t.Error("the order of another payment works")
	}
	form.Set("return_params", "")
	if f.callback(form) != 400 {
		t.Error("no order works")
	}
	if w := f.do("GET", "/v1/api/pay/payway?amount=1&hash=x", "", ""); w.Code != 400 {
		t.Error("changed link", w.Code)
	}
	f.want("/book", "ann", 402)
}

func TestPayWayWrongConfig(t *testing.T) {
	if (PayWay{Key: "x"}).Check() == nil {
		t.Error("no MerchantID works")
	}
	f := newPayWay(t)
	for _, product := range []Product{{Price: "price_1"}, {Price: "9.999 USD"}, {Price: "0.00 USD"}, {Price: "10.5 KHR"}, {Price: "9 USD", Subscription: true}} {
		c := f.module.config
		c.Router, c.Products = gin.New(), map[string]Product{"x": product}
		if New(c).Init() == nil {
			t.Errorf("%+v works", product)
		}
	}
}

func TestPayWaySandbox(t *testing.T) {
	p := PayWayFromEnv()
	if p.Check() != nil || !p.Sandbox {
		t.Skip("set PAYWAY_MERCHANT_ID, PAYWAY_API_KEY and PAYWAY_SANDBOX=true")
	}
	if _, err := p.transaction(context.Background(), "nzunknown000000001"); err == nil || !strings.Contains(err.Error(), "code 6") {
		t.Errorf("want code 6 (not found), got %v", err)
	}
	link, err := p.Checkout(context.Background(), Checkout{UserID: "ann", Name: "book", Product: Product{Price: "1.00 USD"}, ReturnURL: "https://app.example.com/billing", API: "https://app.example.com/api/pay"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	response, err := http.PostForm(p.api()+"/api/payment-gateway/v1/payments/purchase", u.Query())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 2000))
	if response.StatusCode != 200 || !strings.Contains(response.Header.Get("Content-Type"), "text/html") {
		t.Errorf("purchase = %d %s", response.StatusCode, body)
	}
}
