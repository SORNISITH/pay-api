package payapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// PayPal [Public]: takes payments and subscriptions with PayPal.
type PayPal struct {
	ClientID string // "AeA1QIZX..."
	Secret   string // "EGnHDxD_..."
	Sandbox  bool   // true -> test server, no real money
	API      string // "https://api-m.paypal.com" (default)
}

var _ Provider = PayPal{}

var (
	payPalPrice = regexp.MustCompile(`^\d+(\.\d{1,2})? [A-Z]{3}$`)
	payPalID    = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// PayPalFromEnv [Public]: reads PAYPAL_CLIENT_ID, PAYPAL_SECRET and PAYPAL_SANDBOX.
func PayPalFromEnv() PayPal {
	return PayPal{
		ClientID: strings.TrimSpace(os.Getenv("PAYPAL_CLIENT_ID")),
		Secret:   strings.TrimSpace(os.Getenv("PAYPAL_SECRET")),
		Sandbox:  strings.TrimSpace(os.Getenv("PAYPAL_SANDBOX")) == "true",
	}
}

// Check [Public]: reports missing settings.
func (p PayPal) Check() error {
	if p.ClientID == "" || p.Secret == "" {
		return errors.New("pay-api: PayPal needs ClientID and Secret")
	}
	return nil
}

// Checkout [Public]: creates an order or a subscription and returns its PayPal page.
func (p PayPal) Checkout(ctx context.Context, checkout Checkout) (string, error) {
	if len(checkout.Shares) > 0 {
		return "", errShares
	}
	custom := p.seal(checkout.UserID, checkout.Name, checkout.Product.Price)
	if len(custom) > 127 {
		return "", errors.New("paypal: user ID and product name are too long")
	}
	back := checkout.API + "/paypal/return"
	path, body := "/v1/billing/subscriptions", map[string]any{
		"plan_id":   checkout.Product.Price,
		"custom_id": custom,
		"application_context": map[string]any{
			"return_url": back, "cancel_url": checkout.ReturnURL, "user_action": "SUBSCRIBE_NOW", "shipping_preference": "NO_SHIPPING",
		},
	}
	if !checkout.Product.Subscription {
		amount, currency, _ := strings.Cut(checkout.Product.Price, " ")
		path, body = "/v2/checkout/orders", map[string]any{
			"intent":         "CAPTURE",
			"purchase_units": []any{map[string]any{"custom_id": custom, "amount": map[string]string{"currency_code": currency, "value": amount}}},
			"payment_source": map[string]any{"paypal": map[string]any{"experience_context": map[string]any{
				"return_url": back, "cancel_url": checkout.ReturnURL, "user_action": "PAY_NOW", "shipping_preference": "NO_SHIPPING",
			}}},
		}
	}
	client, err := p.login(ctx)
	if err != nil {
		return "", err
	}
	var out struct {
		Links []payPalLink `json:"links"`
	}
	if err := client.call(ctx, http.MethodPost, path, "", body, &out); err != nil {
		return "", err
	}
	for _, link := range out.Links {
		if link.Rel == "payer-action" || link.Rel == "approve" {
			return link.Href, nil
		}
	}
	return "", errors.New("paypal: no payment page in the answer")
}

// Portal [Public]: returns the PayPal page to change the card or cancel.
func (p PayPal) Portal(context.Context, string, string) (string, error) {
	if p.Sandbox {
		return "https://www.sandbox.paypal.com/myaccount/autopay/", nil
	}
	return "https://www.paypal.com/myaccount/autopay/", nil
}

// Webhook [Public]: reads only the ID and asks PayPal for the real state, so a fake webhook changes nothing.
func (p PayPal) Webhook(_ http.Header, body []byte) (Event, error) {
	var in struct {
		Type     string `json:"event_type"`
		Resource struct {
			ID    string       `json:"id"`
			Links []payPalLink `json:"links"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return Event{}, err
	}
	ctx := context.Background()
	switch {
	case in.Type == "CHECKOUT.ORDER.APPROVED":
		return p.order(ctx, in.Resource.ID)
	case strings.HasPrefix(in.Type, "PAYMENT.CAPTURE."):
		id := in.Resource.ID
		// A refund has its own ID and a link to the payment.
		for _, link := range in.Resource.Links {
			if _, capture, ok := strings.Cut(link.Href, "/v2/payments/captures/"); ok && link.Rel == "up" {
				id = capture
			}
		}
		return p.capture(ctx, id)
	case strings.HasPrefix(in.Type, "BILLING.SUBSCRIPTION."):
		return p.subscription(ctx, in.Resource.ID)
	}
	return Event{}, nil
}

// payPalLink [Private]: one link in a PayPal answer.
type payPalLink struct {
	Rel  string `json:"rel"`
	Href string `json:"href"`
}

// payPalAmount [Private]: money in a PayPal answer.
type payPalAmount struct {
	Currency string `json:"currency_code"`
	Value    string `json:"value"`
}

// payPalCapture [Private]: one payment at PayPal.
type payPalCapture struct {
	ID       string       `json:"id"`
	Status   string       `json:"status"`
	CustomID string       `json:"custom_id"`
	Amount   payPalAmount `json:"amount"`
	Updated  time.Time    `json:"update_time"`
}

// order [Private]: takes the money of an approved order and returns its event.
func (p PayPal) order(ctx context.Context, id string) (Event, error) {
	client, err := p.login(ctx)
	if err != nil {
		return Event{}, err
	}
	var out struct {
		Status string `json:"status"`
		Units  []struct {
			CustomID string       `json:"custom_id"`
			Amount   payPalAmount `json:"amount"`
			Payments struct {
				Captures []payPalCapture `json:"captures"`
			} `json:"payments"`
		} `json:"purchase_units"`
	}
	read := func() error {
		err := client.call(ctx, http.MethodGet, "/v2/checkout/orders/", id, nil, &out)
		if err == nil && len(out.Units) != 1 {
			err = fmt.Errorf("paypal: order %s is not from this app", id)
		}
		return err
	}
	if err := read(); err != nil {
		return Event{}, err
	}
	if out.Status == "APPROVED" {
		if _, _, ok := p.open(out.Units[0].CustomID, out.Units[0].Amount.price()); !ok {
			return Event{}, fmt.Errorf("paypal: order %s is not from this app", id)
		}
		// Reads the order again, because the webhook and the return page can come at the same time.
		captureErr := client.call(ctx, http.MethodPost, "/v2/checkout/orders/", id+"/capture", struct{}{}, nil)
		if err := read(); err != nil {
			return Event{}, errors.Join(captureErr, err)
		}
		if len(out.Units[0].Payments.Captures) == 0 {
			return Event{}, errors.Join(captureErr, fmt.Errorf("paypal: order %s is not paid", id))
		}
	}
	if len(out.Units[0].Payments.Captures) == 0 {
		return Event{}, nil
	}
	return p.capture(ctx, out.Units[0].Payments.Captures[0].ID)
}

// capture [Private]: returns the event of a payment.
func (p PayPal) capture(ctx context.Context, id string) (Event, error) {
	client, err := p.login(ctx)
	if err != nil {
		return Event{}, err
	}
	var paid payPalCapture
	if err := client.call(ctx, http.MethodGet, "/v2/payments/captures/", id, nil, &paid); err != nil {
		return Event{}, err
	}
	event := Event{Ref: paid.ID, At: paid.Updated.Unix()}
	event.UserID, event.Product, _ = p.open(paid.CustomID, paid.Amount.price())
	switch paid.Status {
	case "COMPLETED", "PARTIALLY_REFUNDED":
		event.Status = Active
	case "REFUNDED":
		event.Status = Ended
	}
	return event, nil
}

// subscription [Private]: returns the event of a subscription.
func (p PayPal) subscription(ctx context.Context, id string) (Event, error) {
	client, err := p.login(ctx)
	if err != nil {
		return Event{}, err
	}
	var out struct {
		ID         string    `json:"id"`
		Status     string    `json:"status"`
		Plan       string    `json:"plan_id"`
		CustomID   string    `json:"custom_id"`
		Updated    time.Time `json:"status_update_time"`
		Subscriber struct {
			ID string `json:"payer_id"`
		} `json:"subscriber"`
	}
	if err := client.call(ctx, http.MethodGet, "/v1/billing/subscriptions/", id, nil, &out); err != nil {
		return Event{}, err
	}
	event := Event{Ref: out.ID, At: out.Updated.Unix(), Price: out.Plan, Customer: cmp.Or(out.Subscriber.ID, out.ID)}
	event.UserID, event.Product, _ = p.open(out.CustomID, out.Plan)
	switch out.Status {
	case "ACTIVE":
		event.Status = Active
	case "SUSPENDED":
		event.Status = Paused
	case "CANCELLED", "EXPIRED":
		event.Status = Ended
	}
	return event, nil
}

// Cancel [Public]: ends a subscription now, without money back.
func (p PayPal) Cancel(ctx context.Context, ref string) (bool, error) {
	if !strings.HasPrefix(ref, "I-") {
		return false, nil
	}
	now, err := p.subscription(ctx, ref)
	if err != nil || now.Status == Ended {
		return err == nil, err // PayPal refuses to cancel twice
	}
	client, err := p.login(ctx)
	if err != nil {
		return false, err
	}
	err = client.call(ctx, http.MethodPost, "/v1/billing/subscriptions/", ref+"/cancel", map[string]string{"reason": "The account is deleted"}, nil)
	return err == nil, err
}

// price [Private]: returns the amount as "9.90 USD".
func (a payPalAmount) price() string { return a.Value + " " + a.Currency }

// seal [Private]: writes user and product as text that only this server can make for this price.
func (p PayPal) seal(user, product, price string) string {
	text := url.QueryEscape(user) + "|" + url.QueryEscape(product)
	if amount, currency, ok := strings.Cut(price, " "); ok {
		if value, err := strconv.ParseFloat(amount, 64); err == nil {
			price = strconv.FormatFloat(value, 'f', 2, 64) + " " + currency // "9.9" and "9.90" are the same
		}
	}
	mac := hmac.New(sha256.New, []byte("pay-api "+p.Secret))
	mac.Write([]byte(text + "|" + price))
	return text + "|" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// open [Private]: reads a text made by seal; false for another price or another app.
func (p PayPal) open(sealed, price string) (user, product string, ok bool) {
	parts := strings.Split(sealed, "|")
	if len(parts) != 3 {
		return "", "", false
	}
	user, userErr := url.QueryUnescape(parts[0])
	product, productErr := url.QueryUnescape(parts[1])
	if userErr != nil || productErr != nil || !hmac.Equal([]byte(sealed), []byte(p.seal(user, product, price))) {
		return "", "", false
	}
	return user, product, true
}

// payPalClient [Private]: PayPal API with an access token.
type payPalClient struct{ api, token string }

// login [Private]: gets an access token.
func (p PayPal) login(ctx context.Context) (payPalClient, error) {
	client := payPalClient{api: "https://api-m.paypal.com"}
	if p.Sandbox {
		client.api = "https://api-m.sandbox.paypal.com"
	}
	if p.API != "" {
		client.api = strings.TrimRight(p.API, "/")
	}
	request, err := http.NewRequest(http.MethodPost, client.api+"/v1/oauth2/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return client, err
	}
	request.SetBasicAuth(p.ClientID, p.Secret)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		Token string `json:"access_token"`
	}
	if err := payPalSend(ctx, request, &out); err != nil {
		return client, err
	}
	client.token = out.Token
	return client, nil
}

// call [Private]: sends one API request; id is the last part of the path.
func (c payPalClient) call(ctx context.Context, method, path, id string, body, out any) error {
	if name := strings.TrimSuffix(strings.TrimSuffix(id, "/capture"), "/cancel"); strings.HasSuffix(path, "/") && !payPalID.MatchString(name) {
		return fmt.Errorf("paypal: wrong ID %q", id)
	}
	var source []byte
	if body != nil {
		var err error
		if source, err = json.Marshal(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequest(method, c.api+path+id, bytes.NewReader(source))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Content-Type", "application/json")
	if strings.HasSuffix(id, "/capture") {
		request.Header.Set("PayPal-Request-Id", id) // the same request twice takes the money once
	}
	return payPalSend(ctx, request, out)
}

// payPalSend [Private]: sends a request and reads the JSON answer.
func payPalSend(ctx context.Context, request *http.Request, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	response, err := http.DefaultClient.Do(request.WithContext(ctx))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if response.StatusCode/100 != 2 {
		var problem struct {
			Name    string `json:"name"`
			Error   string `json:"error"`
			Details []struct {
				Issue string `json:"issue"`
			} `json:"details"`
		}
		_ = json.Unmarshal(body, &problem)
		text := cmp.Or(problem.Name, problem.Error)
		for _, detail := range problem.Details {
			text += " " + detail.Issue
		}
		return fmt.Errorf("paypal %d: %s", response.StatusCode, text)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// host [Private]: tells the page what PayPal can do.
func (p PayPal) host(h *FrontendConfig) { h.Company, h.NoPlanChange = "PayPal", true }

// mount [Private]: checks the products and mounts the return page.
func (p PayPal) mount(m *Module, group gin.IRouter) error {
	for name, product := range m.config.Products {
		if product.Subscription {
			if !strings.HasPrefix(product.Price, "P-") || !payPalID.MatchString(product.Price) {
				return fmt.Errorf(`pay-api: product %q: Price must be a PayPal plan like "P-5ML4271244454362WXNWU5NQ"`, name)
			}
			continue
		}
		if amount, _, _ := strings.Cut(product.Price, " "); !payPalPrice.MatchString(product.Price) || strings.HasSuffix(product.Price, " KHR") || strings.Trim(amount, "0.") == "" {
			return fmt.Errorf(`pay-api: product %q: Price must look like "9.99 USD", PayPal does not take KHR`, name)
		}
	}
	group.GET("/paypal/return", func(c *gin.Context) { p.handleReturn(c, m) })
	return nil
}

// handleReturn [Route]: GET /api/pay/paypal/return
func (p PayPal) handleReturn(c *gin.Context, m *Module) {
	if id := c.Query("subscription_id"); id != "" {
		event, err := p.subscription(c.Request.Context(), id)
		m.finishReturn(c, event, err)
		return
	}
	// The money must be taken also when the buyer closes the page now.
	event, err := p.order(context.WithoutCancel(c.Request.Context()), c.Query("token"))
	m.finishReturn(c, event, err)
}
