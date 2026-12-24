# pay-api: Payments for a Gin app

Sells products and subscriptions with a Stripe payment page. It saves who paid, and protects routes that need a payment. You can plug in another payment company.

## Configuration

```go
pay := payapi.New(payapi.Config{
	Router: router, Auth: auth, DB: db.DB, Dialect: string(db.Dialect),
	Provider:  payapi.StripeFromEnv(), // STRIPE_KEY STRIPE_WEBHOOK_SECRET
	ReturnURL: "https://app.example.com/account",
	Products: map[string]payapi.Product{
		"pro":  {Price: "price_123", Subscription: true},
		"book": {Price: "price_456"},
	},
})
if err := pay.Init(); err != nil {
	log.Fatal(err)
}
router.GET("/api/report", auth.RequireAuth(), pay.Require("pro"), report) // 402 without payment
```

```js
const r = await fetch('/api/pay/checkout', { method: 'POST', body: JSON.stringify({ product: 'pro' }) });
location.href = (await r.json()).url;
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `Router` | `gin.IRouter` | required |
| `Auth` | `authapi.Authenticator` | required |
| `DB` | `*sql.DB` | required |
| `Provider` | `payapi.Provider` | required: `payapi.StripeFromEnv()` |
| `Products` | `map[string]payapi.Product` | required |
| `ReturnURL` | `string` | required, page after the payment |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Table` | `string` | `"nz_payments"` |
| `Prefix` | `string` | `"/api/pay"` |
| `OnChange` | `func(ctx, Payment) error` | none; can run twice, an error runs it again |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Stripe

- Use a test key (`sk_test_...`) first.
- Webhook address: `https://app.example.com/api/pay/webhook`.
- Webhook events: `checkout.session.completed`, `checkout.session.async_payment_succeeded`, `customer.subscription.updated`, `customer.subscription.deleted`, `charge.refunded`.
- Turn on the customer portal in the Stripe settings.

```bash
stripe listen --forward-to 127.0.0.1:8080/api/pay/webhook # prints the whsec_ secret for local tests
```

## Custom

```go
type MyProvider struct{}

func (MyProvider) Checkout(ctx context.Context, checkout payapi.Checkout) (string, error)      { /* page address */ }
func (MyProvider) Portal(ctx context.Context, customer, returnURL string) (string, error)      { /* page address */ }
func (MyProvider) Webhook(header http.Header, body []byte) (payapi.Event, error)               { /* check the signature */ }

payapi.Config{Provider: MyProvider{}}
```

## API

- `payapi.New(config Config) *Module`
- `payapi.StripeFromEnv() Stripe`
- `(m *Module) Init() error`
- `(m *Module) Require(product string) gin.HandlerFunc`
- `(m *Module) HasPaid(ctx, userID, product string) (bool, error)`
- `(m *Module) Payments(ctx, userID string) ([]Payment, error)`
- `payapi.Provider` interface: `Checkout`, `Portal`, `Webhook`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/pay/me` | own payments |
| `POST` | `/api/pay/checkout` `{"product":"pro"}` | `{"url":"..."}`; `409` already subscribed |
| `POST` | `/api/pay/portal` | `{"url":"..."}` to change the card or cancel |
| `POST` | `/api/pay/webhook` | for the provider only, signature checked |

## Payment status

| Status | Access | When |
| --- | --- | --- |
| `active` | yes | paid; also while Stripe tries a failed card again |
| `paused` | no | the card failed for good, can become active again |
| `ended` | no | cancelled or fully paid back |

## Limits

- A payment counts when the webhook arrives, a few seconds after the customer paid.
- A refund of a subscription does not cancel it: cancel it in Stripe too.
- Disputes (chargebacks) are not handled.
- Two open payment pages can both be paid: cancel the second one in Stripe.
- Deleting a user does not cancel their subscription in Stripe.
