package payapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// PayWay [Public]: takes one-time payments with ABA PayWay (KHQR, cards, wallets).
type PayWay struct {
	MerchantID string // "ec000002"
	Key        string // API key from ABA
	Sandbox    bool   // true -> test server, no real money
	API        string // "https://checkout.payway.com.kh" (default)
	PublicKey  string // RSA public key from ABA, only for Checkout.Shares
	Account    string // "000133879", your own ABA account: gets the rest of a payment with Shares
}

var _ Provider = PayWay{}

var payWayPrice = regexp.MustCompile(`^(\d+(?:\.\d{1,2})? USD|\d+ KHR)$`)

// payWayFields [Private]: form fields in the order of the PayWay hash.
var payWayFields = strings.Fields(`req_time merchant_id tran_id amount items shipping firstname lastname email phone type
	payment_option return_url cancel_url continue_success_url return_deeplink currency custom_fields return_params payout
	lifetime additional_params google_pay_token skip_success_page credit_narration debit_narration`)

// payWayOrder [Private]: what was bought, signed and sent along with the payment.
type payWayOrder struct {
	UserID, Product, Price string
	At                     int64
	Split                  bool `json:",omitempty"`
}

// PayWayFromEnv [Public]: reads PAYWAY_MERCHANT_ID, PAYWAY_API_KEY, PAYWAY_SANDBOX, PAYWAY_PUBLIC_KEY and PAYWAY_ACCOUNT.
func PayWayFromEnv() PayWay {
	return PayWay{
		MerchantID: strings.TrimSpace(os.Getenv("PAYWAY_MERCHANT_ID")),
		Key:        strings.TrimSpace(os.Getenv("PAYWAY_API_KEY")),
		Sandbox:    strings.TrimSpace(os.Getenv("PAYWAY_SANDBOX")) == "true",
		PublicKey:  strings.TrimSpace(os.Getenv("PAYWAY_PUBLIC_KEY")),
		Account:    strings.TrimSpace(os.Getenv("PAYWAY_ACCOUNT")),
	}
}

// Check [Public]: reports missing settings.
func (p PayWay) Check() error {
	if p.MerchantID == "" || p.Key == "" {
		return errors.New("pay-api: PayWay needs MerchantID and Key")
	}
	if (p.PublicKey == "") != (p.Account == "") {
		return errors.New("pay-api: PayWay needs PublicKey and Account together")
	}
	if p.PublicKey == "" {
		return nil
	}
	_, err := p.publicKey()
	return err
}

// Splits [Public]: reports whether Checkout.Shares can be used.
func (p PayWay) Splits() bool { return p.PublicKey != "" && p.Account != "" }

// Checkout [Public]: returns the address of a page that opens PayWay.
func (p PayWay) Checkout(_ context.Context, checkout Checkout) (string, error) {
	amount, currency, _ := strings.Cut(checkout.Product.Price, " ")
	now, tran := time.Now(), rand.Text()[:20]
	order, err := p.seal(tran, payWayOrder{UserID: checkout.UserID, Product: checkout.Name, Price: checkout.Product.Price, At: now.Unix(), Split: len(checkout.Shares) > 0})
	if err != nil {
		return "", err
	}
	payout, err := p.payout(checkout.Product.Price, checkout.Shares)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"req_time":             {now.UTC().Format("20060102150405")},
		"merchant_id":          {p.MerchantID},
		"tran_id":              {tran},
		"amount":               {amount},
		"currency":             {currency},
		"return_url":           {base64.StdEncoding.EncodeToString([]byte(checkout.API + "/webhook"))},
		"cancel_url":           {checkout.ReturnURL},
		"continue_success_url": {checkout.API + "/payway/return?" + url.Values{"tran_id": {tran}, "order": {order}}.Encode()},
		"return_params":        {order},
		"lifetime":             {"60"}, // minutes
		"skip_success_page":    {"1"},
	}
	if payout != "" {
		form.Set("payout", payout)
	}
	form.Set("hash", p.formHash(form))
	return checkout.API + "/payway?" + form.Encode(), nil
}

// Portal [Public]: not offered by PayWay.
func (p PayWay) Portal(context.Context, string, string) (string, error) {
	return "", errors.New("payway: no customer page")
}

// Webhook [Public]: checks our order signature and asks PayWay for the real state.
func (p PayWay) Webhook(_ http.Header, body []byte) (Event, error) {
	var in struct {
		Tran  string `json:"tran_id"`
		Order string `json:"return_params"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return Event{}, err
	}
	return p.confirm(context.Background(), in.Tran, in.Order)
}

// confirm [Private]: returns the event of a payment that PayWay knows.
func (p PayWay) confirm(ctx context.Context, tran, sealed string) (Event, error) {
	order, err := p.open(tran, sealed)
	if err != nil {
		return Event{}, err
	}
	paid, err := p.transaction(ctx, tran)
	if err != nil {
		return Event{}, err
	}
	event := Event{Ref: tran, UserID: order.UserID, Product: order.Product, At: order.At}
	switch paid.Status {
	case "APPROVED", "REFUNDED":
	default:
		return Event{}, fmt.Errorf("payway: %s is %q", tran, paid.Status)
	}
	// The PayWay hash has no separators, so a buyer can move digits from amount to another field.
	amount, currency, _ := strings.Cut(order.Price, " ")
	price, err := strconv.ParseFloat(amount, 64)
	if err != nil || math.Abs(paid.Original-price) > 0.001 || !(dollars(paid.Paid, paid.Currency) >= 0.7*dollars(price-paid.Discount, currency)) {
		return Event{}, fmt.Errorf("payway: %s: %v of %v, paid %v %s, does not match %s", tran, paid.Paid, paid.Original, paid.Paid, paid.Currency, order.Price)
	}
	event.Status = Active
	if paid.Status == "REFUNDED" && paid.Refunded >= paid.Total-0.001 { // less: only a part was paid back
		event.Status = Ended
	}
	return event, nil
}

// dollars [Private]: about the value in USD, to find a changed currency; NaN for others.
func dollars(amount float64, currency string) float64 {
	switch currency {
	case "USD":
		return amount
	case "KHR":
		return amount / 4000
	}
	return math.NaN()
}

// payWayTransaction [Private]: state of a payment at PayWay.
type payWayTransaction struct {
	Status   string  `json:"payment_status"`
	Original float64 `json:"original_amount"`
	Discount float64 `json:"discount_amount"`
	Total    float64 `json:"total_amount"`
	Refunded float64 `json:"refund_amount"`
	Paid     float64 `json:"payment_amount"`
	Currency string  `json:"payment_currency"`
}

// transaction [Private]: asks PayWay for a payment.
func (p PayWay) transaction(ctx context.Context, tran string) (payWayTransaction, error) {
	var none payWayTransaction
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	now := time.Now().UTC().Format("20060102150405")
	body, err := json.Marshal(map[string]string{"req_time": now, "merchant_id": p.MerchantID, "tran_id": tran, "hash": p.sign(now + p.MerchantID + tran)})
	if err != nil {
		return none, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api()+"/api/payment-gateway/v1/payments/check-transaction-2", bytes.NewReader(body))
	if err != nil {
		return none, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return none, err
	}
	defer response.Body.Close()
	var out struct {
		Data   payWayTransaction `json:"data"`
		Status struct {
			Code    any    `json:"code"` // "00" or 6
			Message string `json:"message"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&out); err != nil {
		return none, fmt.Errorf("payway %d: %w", response.StatusCode, err)
	}
	if code := fmt.Sprint(out.Status.Code); response.StatusCode != http.StatusOK || code != "00" {
		return none, fmt.Errorf("payway %d: code %s: %s", response.StatusCode, code, out.Status.Message)
	}
	return out.Data, nil
}

// api [Private]: returns the address of the PayWay server.
func (p PayWay) api() string {
	switch {
	case p.API != "":
		return strings.TrimRight(p.API, "/")
	case p.Sandbox:
		return "https://checkout-sandbox.payway.com.kh"
	}
	return "https://checkout.payway.com.kh"
}

// sign [Private]: returns the PayWay hash of a text.
func (p PayWay) sign(text string) string {
	mac := hmac.New(sha512.New, []byte(p.Key))
	mac.Write([]byte(text))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// formHash [Private]: returns the hash of a payment form.
func (p PayWay) formHash(form url.Values) string {
	var text strings.Builder
	for _, name := range payWayFields {
		text.WriteString(form.Get(name))
	}
	return p.sign(text.String())
}

// seal [Private]: writes an order as text that only this server can make.
func (p PayWay) seal(tran string, order payWayOrder) (string, error) {
	source, err := json.Marshal(order)
	if err != nil {
		return "", err
	}
	text := base64.RawURLEncoding.EncodeToString(source)
	return text + "." + p.orderHash(tran, text), nil
}

// open [Private]: reads an order made by seal for the same payment.
func (p PayWay) open(tran, sealed string) (payWayOrder, error) {
	var order payWayOrder
	text, hash, _ := strings.Cut(sealed, ".")
	if tran == "" || !hmac.Equal([]byte(hash), []byte(p.orderHash(tran, text))) {
		return order, errors.New("payway: wrong order signature")
	}
	source, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return order, err
	}
	return order, json.Unmarshal(source, &order)
}

// orderHash [Private]: signs an order, never equal to a PayWay hash.
func (p PayWay) orderHash(tran, text string) string {
	mac := hmac.New(sha512.New512_256, []byte("pay-api order "+p.Key))
	mac.Write([]byte(tran + "." + text))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

var payWayPage = template.Must(template.New("payway").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Payment</title>
<style>
:root{color-scheme:light dark;--text:light-dark(#26101b,#f8e9ef);--bg:light-dark(#fff,#1b0c14)}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--text);font:1.125rem/1.5 "Segoe UI Variable Text","Avenir Next","Noto Sans",Ubuntu,Cantarell,sans-serif}
form{width:min(22rem,100% - 2.5rem)}
h1{margin:0;font-size:2.25rem;line-height:1.1;letter-spacing:-.04em}
p{margin:.75rem 0 1.75rem}
button{width:100%;padding:.8125rem;border:0;border-radius:.5rem;background:light-dark(#5b1238,#ffb3cb);color:light-dark(#fff,#3a0a22);font:inherit;font-weight:600;cursor:pointer}
:focus-visible{outline:2px solid;outline-offset:2px}
</style>
<form method="post" action="{{.Action}}">
{{range $name, $value := .Fields}}<input type="hidden" name="{{$name}}" value="{{index $value 0}}">
{{end}}<h1>Opening PayWay</h1>
<p>You pay on the page of PayWay. If it does not open, press the button.</p>
<button>Continue to payment</button>
</form>
<script>document.forms[0].submit()</script>
</html>
`))

// mount [Private]: checks the products and mounts the PayWay pages.
func (p PayWay) mount(m *Module, group gin.IRouter) error {
	for name, product := range m.config.Products {
		if product.Subscription {
			return fmt.Errorf("pay-api: product %q: PayWay takes one-time payments only", name)
		}
		if amount, _, _ := strings.Cut(product.Price, " "); !payWayPrice.MatchString(product.Price) || strings.Trim(amount, "0.") == "" {
			return fmt.Errorf(`pay-api: product %q: Price must look like "9.99 USD" or "40000 KHR"`, name)
		}
	}
	group.GET("/payway", p.handleForm)
	group.GET("/payway/return", func(c *gin.Context) { p.handleReturn(c, m) })
	return nil
}

// handleForm [Route]: GET /api/pay/payway
func (p PayWay) handleForm(c *gin.Context) {
	form := c.Request.URL.Query()
	if !hmac.Equal([]byte(form.Get("hash")), []byte(p.formHash(form))) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "wrong payment link"})
		return
	}
	var page bytes.Buffer
	if err := payWayPage.Execute(&page, struct {
		Action string
		Fields url.Values
	}{p.api() + "/api/payment-gateway/v1/payments/purchase", form}); err != nil {
		_ = c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
	c.Header("Referrer-Policy", "strict-origin-when-cross-origin") // PayWay checks the domain
	c.Data(http.StatusOK, "text/html; charset=utf-8", page.Bytes())
}

// handleReturn [Route]: GET /api/pay/payway/return
func (p PayWay) handleReturn(c *gin.Context, m *Module) {
	// A buyer can move the shares into return_params, then only the webhook sees a wrong signature.
	if order, err := p.open(c.Query("tran_id"), c.Query("order")); err == nil && order.Split {
		m.finishReturn(c, Event{}, nil)
		return
	}
	event, err := p.confirm(c.Request.Context(), c.Query("tran_id"), c.Query("order"))
	m.finishReturn(c, event, err)
}

// host [Private]: tells the page what PayWay can do.
func (p PayWay) host(h *FrontendConfig) { h.Company, h.NoPortal = "PayWay", true }
