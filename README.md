# pay-api: Payments for a Gin app

**[Example](https://sornisith.github.io/example/pay-api)**

Sells products and subscriptions with a Stripe or PayPal payment page, or products with ABA PayWay (KHQR, cards, Google Pay). It saves who paid, and protects routes that need a payment. You can plug in another payment company.

## Configuration

```go
pay := payapi.New(payapi.Config{
	Router: router, Auth: auth, DB: db.DB, Dialect: string(db.Dialect),
	Provider:  payapi.StripeFromEnv(), // STRIPE_KEY STRIPE_WEBHOOK_SECRET
	ReturnURL: "https://app.example.com/account",
	Products: map[string]payapi.Product{
		"pro":  {Price: "price_123", Subscription: true, Title: "Pro", PriceText: "$9 a month", Features: []string{"20 projects"}},
		"book": {Price: "price_456"},
	},
})
if err := pay.Init(); err != nil {
	log.Fatal(err)
}
router.GET("/api/report", auth.RequireAuth(), pay.Require("pro"), report) // 402 without payment
```

Page with the plans and payments, on `/api/pay/ui` or your own address:

```go
payapi.Config{ReturnURL: "https://app.example.com/billing", UI: payui.New(payui.Config{Prefix: "/billing", Style: "ticket"})} // rows, table, ticket, poster, receipt
```

Or your own button:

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
| `Provider` | `payapi.Provider` | required: `payapi.StripeFromEnv()` `payapi.PayPalFromEnv()` or `payapi.PayWayFromEnv()` |
| `Products` | `map[string]payapi.Product` | required without `DisableUI` |
| `ReturnURL` | `string` | required, page after the payment |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Table` | `string` | `"nz_payments"` |
| `Prefix` | `string` | `"/api/pay"` |
| `OnChange` | `func(ctx, Payment) error` | none; can run twice, an error runs it again |
| `Logger` | `*slog.Logger` | `slog.Default()` |
| `UI` | `payapi.Frontend` | `payui.New(payui.Config{...})` or your own (default: `pay-ui` on `/api/pay/ui`) |
| `DisableUI` | `bool` | `false`; `true` = no page |
| `ManySubscriptions` | `bool` | `false`: one subscription for each user; `true`: different ones at the same time |

## Stripe

- Use a test key (`sk_test_...`) first.
- Webhook address: `https://app.example.com/api/pay/webhook`.
- Webhook events: `checkout.session.completed`, `checkout.session.async_payment_succeeded`, `customer.subscription.updated`, `customer.subscription.deleted`, `charge.refunded`, `charge.dispute.created`, `charge.dispute.closed`.
- Turn on the customer portal in the Stripe settings. More than one plan: also turn on "switch plans" there and add your plans.

```bash
stripe listen --forward-to 127.0.0.1:8080/api/pay/webhook # prints the whsec_ secret for local tests
```

## PayPal

```go
payapi.Config{
	Provider: payapi.PayPalFromEnv(), // PAYPAL_CLIENT_ID PAYPAL_SECRET PAYPAL_SANDBOX=true
	Products: map[string]payapi.Product{
		"book": {Price: "9.99 USD"},
		"pro":  {Price: "P-5ML4271244454362WXNWU5NQ", Subscription: true, PriceText: "$9 a month"}, // plan ID
	},
}
```

- Test keys: https://developer.paypal.com/dashboard/applications/sandbox
- Webhook address: `https://app.example.com/api/pay/webhook`.
- Webhook events: `CHECKOUT.ORDER.APPROVED`, all `PAYMENT.CAPTURE.*`, all `BILLING.SUBSCRIPTION.*`.
- Every webhook is checked by asking PayPal for the payment, so no webhook ID is needed.
- The API must be on the same domain as `ReturnURL`.
- No KHR.
- To change the plan: cancel at PayPal, then buy the other one.
- Cancel ends the access at once, also when the month is paid.
- User ID and product name together: about 100 letters.

```bash
PAYPAL_CLIENT_ID=... PAYPAL_SECRET=... PAYPAL_SANDBOX=true go test -run PayPalSandbox -v . # checks your test keys
```

## ABA PayWay

```go
payapi.Config{
	Provider: payapi.PayWayFromEnv(), // PAYWAY_MERCHANT_ID PAYWAY_API_KEY PAYWAY_SANDBOX=true
	Products: map[string]payapi.Product{"book": {Price: "9.99 USD"}, "course": {Price: "40000 KHR"}},
}
```

Split a payment, the seller gets a part and you keep the rest:

```go
payway := payapi.PayWayFromEnv() // also PAYWAY_PUBLIC_KEY (from ABA) and PAYWAY_ACCOUNT (your ABA account, gets the rest)
name, err := payway.AddPayee(ctx, "000133879") // once for each seller; payapi.ErrPayee: ABA does not take this account
url, err := payway.Checkout(ctx, payapi.Checkout{
	UserID: user.ID, Name: "order:1", Product: payapi.Product{Price: "100.00 USD"},
	Shares: []payapi.Share{{Account: "000133879", Price: "97.00 USD"}},
	ReturnURL: "https://app.example.com/orders", API: "https://app.example.com/api/pay",
})
```

- ABA must turn on "Split & Payout" for you. Add your own account with `AddPayee` too.
- A split payment counts only when PayWay calls the webhook, coming back to the page is not enough.
- Test keys: https://sandbox.payway.com.kh/register-sandbox/
- One-time payments only: `Subscription: true` is refused by `Init`.
- PayWay must allow the domain of `ReturnURL`. The API must be on the same domain.
- Payment methods are the ones ABA turned on for your account.
- Every payment is checked with PayWay: state, amount and currency.
- A payment page works for 60 minutes.
- PayWay sends no news about refunds: after a full refund run `UPDATE nz_payments SET status = 'ended' WHERE ref = '...'`, `ref` is the transaction ID.
- No customer page: `/api/pay/portal` does not work.

```bash
PAYWAY_MERCHANT_ID=... PAYWAY_API_KEY=... PAYWAY_SANDBOX=true go test -run Sandbox -v . # checks your test keys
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
- `payapi.PayWayFromEnv() PayWay`, `(p PayWay) Splits() bool`, `AddPayee(ctx, account) (name string, err error)`, `payapi.ErrPayee`
- `payapi.PayPalFromEnv() PayPal`
- `(m *Module) Init() error`
- `(m *Module) Require(product string) gin.HandlerFunc`
- `(m *Module) HasPaid(ctx, userID, product string) (bool, error)`
- `(m *Module) Payments(ctx, userID string) ([]Payment, error)`
- `(m *Module) DeleteUser(ctx, userID string) error`: stops the subscriptions of a user, for `authapi.Config{OnDelete}`
- `payapi.Canceler` interface: `Cancel(ctx, ref string) (bool, error)`, optional for a `Provider`; Stripe and PayPal have it
- `payapi.Provider` interface: `Checkout`, `Portal`, `Webhook`
- `payapi.Frontend` interface: `Mount(router gin.IRouter, config FrontendConfig) error`
- `payapi.Product`: `Price`, `Subscription`; for the page: `Title`, `PriceText`, `Features`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/pay/me` | own payments |
| `POST` | `/api/pay/checkout` `{"product":"pro"}` | `{"url":"..."}`; `409` already has a subscription |
| `POST` | `/api/pay/portal` | `{"url":"..."}` to change the card or plan, or cancel |
| `POST` | `/api/pay/webhook` | for the provider only, signature checked |
| `GET` | `/api/pay/paypal/return` | only with PayPal: takes the money, then opens `ReturnURL` |
| `GET` | `/api/pay/payway` `/api/pay/payway/return` | only with PayWay: opens the payment page, comes back from it |
| `GET` | `/api/pay/ui` | page from `pay-ui` |

## Payment status

| Status | Access | When |
| --- | --- | --- |
| `active` | yes | paid; also while Stripe tries a failed card again |
| `paused` | no | the card failed for good, can become active again |
| `ended` | no | cancelled or fully paid back |

## Limits

- A payment counts when the webhook arrives, a few seconds after the customer paid.
- A refund of a subscription does not cancel it: cancel it in Stripe too.
- Disputes (the customer asks the bank for the money back): only with Stripe and only for one-time payments; paused until the bank decides.
- Two open payment pages can both be paid: the second subscription is cancelled and the log has an error, pay its money back by hand.
- Keep the products of old subscriptions in `Products`, or their users can buy a second plan.
- Deleting a user stops the subscription only when `authapi.Config{OnDelete}` calls `DeleteUser`. PayWay has no subscriptions here.
