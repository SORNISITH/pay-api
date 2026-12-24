package payapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Stripe [Public]: takes payments with Stripe.
type Stripe struct {
	Key           string // "sk_test_..."
	WebhookSecret string // "whsec_..."
	API           string // "https://api.stripe.com" (default)
}

var _ Provider = Stripe{}

// StripeFromEnv [Public]: reads STRIPE_KEY and STRIPE_WEBHOOK_SECRET.
func StripeFromEnv() Stripe {
	return Stripe{Key: strings.TrimSpace(os.Getenv("STRIPE_KEY")), WebhookSecret: strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET"))}
}

// Check [Public]: reports missing settings.
func (s Stripe) Check() error {
	if s.Key == "" || s.WebhookSecret == "" {
		return errors.New("pay-api: Stripe needs Key and WebhookSecret")
	}
	return nil
}

// Checkout [Public]: creates a payment page.
func (s Stripe) Checkout(ctx context.Context, checkout Checkout) (string, error) {
	form := url.Values{
		"mode":                    {"payment"},
		"line_items[0][price]":    {checkout.Product.Price},
		"line_items[0][quantity]": {"1"},
		"client_reference_id":     {checkout.UserID},
		"metadata[product]":       {checkout.Name},
		"success_url":             {checkout.ReturnURL},
		"cancel_url":              {checkout.ReturnURL},
	}
	if checkout.Customer != "" {
		form.Set("customer", checkout.Customer)
	} else if checkout.Email != "" {
		form.Set("customer_email", checkout.Email)
	}
	if checkout.Product.Subscription {
		form.Set("mode", "subscription")
		form.Set("subscription_data[metadata][user_id]", checkout.UserID)
		form.Set("subscription_data[metadata][product]", checkout.Name)
	} else if checkout.Customer == "" {
		form.Set("customer_creation", "always")
	}
	return s.page(ctx, "/v1/checkout/sessions", form)
}

// Portal [Public]: creates a page to change the card or cancel.
func (s Stripe) Portal(ctx context.Context, customer, returnURL string) (string, error) {
	return s.page(ctx, "/v1/billing_portal/sessions", url.Values{"customer": {customer}, "return_url": {returnURL}})
}

// page [Private]: calls Stripe and returns the address of the new page.
func (s Stripe) page(ctx context.Context, path string, form url.Values) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	api := s.API
	if api == "" {
		api = "https://api.stripe.com"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+s.Key)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var out struct {
		URL   string `json:"url"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("stripe %d: %w", response.StatusCode, err)
	}
	if response.StatusCode != http.StatusOK || out.URL == "" {
		return "", fmt.Errorf("stripe %d: %s", response.StatusCode, out.Error.Message)
	}
	return out.URL, nil
}

// Webhook [Public]: checks the signature and reads the event.
func (s Stripe) Webhook(header http.Header, body []byte) (Event, error) {
	if err := s.verify(header.Get("Stripe-Signature"), body, time.Now()); err != nil {
		return Event{}, err
	}
	var in struct {
		Type    string `json:"type"`
		Created int64  `json:"created"`
		Data    struct {
			Object struct {
				ID            string            `json:"id"`
				Mode          string            `json:"mode"`
				Status        string            `json:"status"`
				PaymentStatus string            `json:"payment_status"`
				UserID        string            `json:"client_reference_id"`
				Refunded      bool              `json:"refunded"`
				Metadata      map[string]string `json:"metadata"`
				Customer      id                `json:"customer"`
				Payment       id                `json:"payment_intent"`
				Subscription  id                `json:"subscription"`
				Items         struct {
					Data []struct {
						Price id `json:"price"`
					} `json:"data"`
				} `json:"items"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return Event{}, err
	}
	object := in.Data.Object
	event := Event{UserID: object.UserID, Product: object.Metadata["product"], Customer: string(object.Customer), At: in.Created}
	switch in.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		event.Ref = string(object.Payment)
		if object.Mode == "subscription" {
			event.Ref = string(object.Subscription)
		}
		if event.Ref == "" {
			event.Ref = object.ID // a free order has no payment
		}
		// "unpaid": a slow bank payment, the second event comes later.
		if object.PaymentStatus != "unpaid" {
			event.Status = Active
		}
	case "customer.subscription.updated", "customer.subscription.deleted":
		event.Ref, event.UserID = object.ID, object.Metadata["user_id"]
		if len(object.Items.Data) > 0 {
			event.Price = string(object.Items.Data[0].Price)
		}
		switch object.Status {
		case "active", "trialing", "past_due": // past_due: Stripe tries the card again
			event.Status = Active
		case "unpaid", "paused":
			event.Status = Paused
		case "canceled", "incomplete_expired":
			event.Status = Ended
		}
	case "charge.refunded":
		event.Ref, event.UserID = string(object.Payment), ""
		if object.Refunded { // false: only a part was paid back
			event.Status = Ended
		}
	}
	return event, nil
}

// verify [Private]: checks the signature and its age.
func (s Stripe) verify(signature string, body []byte, now time.Time) error {
	stamp, valid := "", false
	var signatures []string
	for _, part := range strings.Split(signature, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch key {
		case "t":
			stamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || s.WebhookSecret == "" {
		return errors.New("stripe: no valid signature")
	}
	mac := hmac.New(sha256.New, []byte(s.WebhookSecret))
	mac.Write([]byte(stamp + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, text := range signatures {
		got, err := hex.DecodeString(text)
		valid = valid || (err == nil && hmac.Equal(got, want))
	}
	if !valid {
		return errors.New("stripe: wrong signature")
	}
	if age := now.Sub(time.Unix(seconds, 0)); age > 5*time.Minute || age < -5*time.Minute {
		return errors.New("stripe: signature is too old")
	}
	return nil
}

// id [Private]: an ID that Stripe sends as text, null or a full object.
type id string

// UnmarshalJSON [Public]: reads the ID.
func (i *id) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '{' {
		var object struct {
			ID string `json:"id"`
		}
		err := json.Unmarshal(data, &object)
		*i = id(object.ID)
		return err
	}
	return json.Unmarshal(data, (*string)(i))
}
