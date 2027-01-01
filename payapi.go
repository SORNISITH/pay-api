// Package payapi:
//
//	pay := payapi.New(payapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect),
//		Provider: payapi.StripeFromEnv(), ReturnURL: "https://app.example.com/account",
//		Products: map[string]payapi.Product{"pro": {Price: "price_123", Subscription: true}}})
//	err := pay.Init()
//	r.GET("/api/report", auth.RequireAuth(), pay.Require("pro"), report)
//
// Routes: GET /api/pay/me  POST /api/pay/checkout /api/pay/portal /api/pay/webhook
// Custom: Config{Provider: payapi.PayPalFromEnv()} Config{Provider: payapi.PayWayFromEnv()} Config{Provider: myProvider, OnChange: sendReceipt}
package payapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	payui "github.com/SORNISITH/pay-ui"
	"github.com/gin-gonic/gin"
)

// Status [Public]: state of a payment.
type Status string

const (
	Active Status = "active" // paid
	Paused Status = "paused" // the card failed, can become active again
	Ended  Status = "ended"  // cancelled or paid back, never active again
)

// Product [Public]: something to sell.
type Product struct {
	Price        string   // "price_123", ID at the provider; PayWay and PayPal: "9.99 USD"; PayPal subscription: "P-123"
	Subscription bool     // true: paid again every month or year
	Title        string   // "Pro", on the page (default: name in Products)
	PriceText    string   // "$9 / month", on the page; the real price comes from the provider
	Features     []string // []string{"10 projects", "Email help"}, on the page
}

// Checkout [Public]: data for a payment page.
type Checkout struct {
	UserID, Email, Name string
	Customer            string // ID from an earlier payment, or ""
	Product             Product
	ReturnURL           string
	API                 string  // "https://app.example.com/api/pay", on the host of ReturnURL
	Shares              []Share // parts for other people, the rest is yours; only PayWay
}

// Share [Public]: a part of a payment that goes to somebody else.
type Share struct {
	Account string // ABA account or merchant ID, added with PayWay.AddPayee
	Price   string // "97.00 USD", the currency of the payment
}

// errShares [Private]: the whole payment would go to you and nothing to the others.
var errShares = errors.New("pay-api: only PayWay can split a payment")

// Event [Public]: news about a payment from the provider.
type Event struct {
	Ref      string // ID of the payment or subscription
	UserID   string
	Product  string
	Customer string
	Status   Status // "" is ignored
	At       int64  // Unix seconds
	Price    string // "price_123" of a subscription now, "" when not known; it changes when the user changes the plan
}

// Provider [Interface]: payment company.
type Provider interface {
	Checkout(ctx context.Context, checkout Checkout) (pageURL string, err error)
	Portal(ctx context.Context, customer, returnURL string) (pageURL string, err error)
	Webhook(header http.Header, body []byte) (Event, error)
}

// Canceler [Interface]: a Provider that ends a subscription now; false when ref is a payment and not a subscription.
type Canceler interface {
	Cancel(ctx context.Context, ref string) (bool, error)
}

// providerPages [Private]: a provider of this module with its own routes.
type providerPages interface {
	mount(m *Module, group gin.IRouter) error
	host(h *FrontendConfig)
}

// Payment [Public]: one saved payment or subscription.
type Payment struct {
	Ref       string    `json:"ref"`
	UserID    string    `json:"-"`
	Product   string    `json:"product"`
	Customer  string    `json:"-"`
	Status    Status    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router            gin.IRouter                                // required
	Auth              authapi.Authenticator                      // required
	DB                *sql.DB                                    // required
	Provider          Provider                                   // required: payapi.StripeFromEnv() | payapi.PayPalFromEnv() | payapi.PayWayFromEnv()
	Products          map[string]Product                         // {"pro": {Price: "price_123", Subscription: true}}, required without DisableUI
	ReturnURL         string                                     // required: "https://app.example.com/account"
	Dialect           string                                     // "sqlite" (default) | "postgres" | "mysql"
	Table             string                                     // "nz_payments" (default)
	Prefix            string                                     // "/api/pay" (default)
	OnChange          func(ctx context.Context, p Payment) error // send a receipt; can run twice, an error runs it again
	Logger            *slog.Logger                               // slog.Default() (default)
	UI                Frontend                                   // payui.New(payui.Config{Prefix: "/billing"}) (default pay-ui on {Prefix}/ui)
	DisableUI         bool                                       // true -> no page
	ManySubscriptions bool                                       // true -> a user can pay for different subscriptions at the same time
}

// FrontendConfig [Public]: settings passed to a Frontend.
type FrontendConfig = payui.Host

// Frontend [Interface]: mounts the page.
type Frontend interface {
	Mount(router gin.IRouter, config FrontendConfig) error
}

// Module [Public]: takes payments.
type Module struct{ config Config }

var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,50}$`)

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.Table == "" {
		config.Table = "nz_payments"
	}
	if config.Prefix == "" {
		config.Prefix = "/api/pay"
	}
	config.Prefix = strings.TrimRight(config.Prefix, "/")
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{config: config}
}

// Init [Public]: checks the settings, creates the table and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.Router == nil || c.Auth == nil || c.DB == nil || c.Provider == nil {
		return errors.New("pay-api: Router, Auth, DB and Provider are required")
	}
	if len(c.Products) == 0 && !c.DisableUI {
		return errors.New("pay-api: Products is required")
	}
	for name, product := range c.Products {
		if name == "" || len(name) > 100 || product.Price == "" {
			return fmt.Errorf("pay-api: product %q needs a name and a Price", name)
		}
	}
	if u, err := url.Parse(c.ReturnURL); err != nil || u.Host == "" {
		return errors.New("pay-api: ReturnURL must be a full address")
	}
	if check, ok := c.Provider.(interface{ Check() error }); ok {
		if err := check.Check(); err != nil {
			return err
		}
	}
	if !tableName.MatchString(c.Table) {
		return fmt.Errorf("pay-api: wrong Table %q", c.Table)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	index := ""
	if c.Dialect == "mysql" {
		index = ", INDEX {t}_user (user_id)"
	}
	if _, err := m.exec(ctx, "CREATE TABLE IF NOT EXISTS {t} (ref VARCHAR(191) PRIMARY KEY, user_id VARCHAR(191) NOT NULL, product VARCHAR(100) NOT NULL, customer VARCHAR(191) NOT NULL, status VARCHAR(20) NOT NULL, updated_at BIGINT NOT NULL"+index+")"); err != nil {
		return fmt.Errorf("pay-api: create table: %w", err)
	}
	if c.Dialect != "mysql" {
		if _, err := m.exec(ctx, "CREATE INDEX IF NOT EXISTS {t}_user ON {t} (user_id)"); err != nil {
			return fmt.Errorf("pay-api: create index: %w", err)
		}
	}
	group := c.Router.Group(c.Prefix)
	group.GET("/me", c.Auth.RequireAuth(), m.handleMe)
	group.POST("/checkout", c.Auth.RequireAuth(), m.handleCheckout)
	group.POST("/portal", c.Auth.RequireAuth(), m.handlePortal)
	group.POST("/webhook", m.handleWebhook)
	pages, hasPages := c.Provider.(providerPages)
	if hasPages {
		if err := pages.mount(m, group); err != nil {
			return err
		}
	}
	if c.DisableUI {
		return nil
	}
	plans := make([]payui.Plan, 0, len(c.Products))
	for id, p := range c.Products {
		plans = append(plans, payui.Plan{ID: id, Title: p.Title, Price: p.PriceText, Features: p.Features, Subscription: p.Subscription})
	}
	host := FrontendConfig{Prefix: c.Prefix + "/ui", API: basePath(c.Router) + c.Prefix, Plans: plans, ManySubscriptions: c.ManySubscriptions}
	if hasPages {
		pages.host(&host)
	}
	if auth, ok := c.Auth.(*authapi.Module); ok {
		host.LoginURL = auth.Routes.LoginPage
	}
	ui := c.UI
	if ui == nil {
		ui = payui.New(payui.Config{})
	}
	return ui.Mount(c.Router, host)
}

// Payments [Public]: returns the payments of a user, newest first.
func (m *Module) Payments(ctx context.Context, userID string) ([]Payment, error) {
	return m.query(ctx, "WHERE user_id = ? ORDER BY updated_at DESC, ref", userID)
}

// HasPaid [Public]: reports whether a user has an active payment for a product.
func (m *Module) HasPaid(ctx context.Context, userID, product string) (bool, error) {
	payments, err := m.query(ctx, "WHERE user_id = ? AND product = ? AND status = 'active'", userID, product)
	return len(payments) > 0, err
}

// Require [Public]: lets only users who paid for a product pass, others get 402.
func (m *Module) Require(product string) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, ok := m.config.Auth.CurrentUser(c)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"authenticated": false})
			return
		}
		paid, err := m.HasPaid(c.Request.Context(), user.ID, product)
		if err != nil {
			m.fail(c, "read payments", err)
			return
		}
		if !paid {
			c.AbortWithStatusJSON(http.StatusPaymentRequired, gin.H{"error": "payment required", "product": product})
		}
	}
}

// DeleteUser [Public]: cancels the subscriptions of a user, for authapi.Config{OnDelete}; the payments stay for your books.
func (m *Module) DeleteUser(ctx context.Context, userID string) error {
	payments, err := m.query(ctx, "WHERE user_id = ? AND status <> 'ended'", userID)
	if err != nil {
		return err
	}
	for _, p := range payments {
		canceler, ok := m.config.Provider.(Canceler)
		if !ok {
			if m.config.Products[p.Product].Subscription {
				return fmt.Errorf("pay-api: the provider cannot cancel %q, it needs a Cancel method", p.Product)
			}
			continue
		}
		cancelled, err := canceler.Cancel(ctx, p.Ref)
		if err != nil {
			return fmt.Errorf("pay-api: cancel the subscription: %w", err)
		}
		if cancelled {
			if err := m.apply(ctx, Event{Ref: p.Ref, Status: Ended, At: time.Now().Unix()}); err != nil {
				return err
			}
		}
	}
	return nil
}

// handleMe [Route]: GET /api/pay/me
func (m *Module) handleMe(c *gin.Context) {
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	payments, err := m.Payments(c.Request.Context(), user.ID)
	if err != nil {
		m.fail(c, "read payments", err)
		return
	}
	c.JSON(http.StatusOK, payments)
}

// handleCheckout [Route]: POST /api/pay/checkout
func (m *Module) handleCheckout(c *gin.Context) {
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	var in struct {
		Product string `json:"product"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return
	}
	product, ok := m.config.Products[in.Product]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown product"})
		return
	}
	ctx := c.Request.Context()
	if product.Subscription {
		// A paused subscription still exists, a second one would cost twice.
		payments, err := m.query(ctx, "WHERE user_id = ? AND status <> 'ended'", user.ID)
		if err != nil {
			m.fail(c, "read payments", err)
			return
		}
		for _, p := range payments {
			if m.conflict(p, in.Product) {
				c.JSON(http.StatusConflict, gin.H{"error": "you already have a subscription, use the portal to change it"})
				return
			}
		}
	}
	customer, err := m.customer(ctx, user.ID)
	if err != nil {
		m.fail(c, "read payments", err)
		return
	}
	page, err := m.config.Provider.Checkout(ctx, Checkout{UserID: user.ID, Email: user.ContactEmail(), Name: in.Product, Customer: customer, Product: product, ReturnURL: m.config.ReturnURL, API: m.address()})
	if err != nil {
		m.config.Logger.Error("pay-api: checkout", "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not open the payment page"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": page})
}

// address [Private]: returns the full address of the API.
func (m *Module) address() string {
	u, _ := url.Parse(m.config.ReturnURL) // checked in Init
	return u.Scheme + "://" + u.Host + basePath(m.config.Router) + m.config.Prefix
}

// handlePortal [Route]: POST /api/pay/portal
func (m *Module) handlePortal(c *gin.Context) {
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	customer, err := m.customer(c.Request.Context(), user.ID)
	if err != nil {
		m.fail(c, "read payments", err)
		return
	}
	if customer == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "no payments yet"})
		return
	}
	page, err := m.config.Provider.Portal(c.Request.Context(), customer, m.config.ReturnURL)
	if err != nil {
		m.config.Logger.Error("pay-api: portal", "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not open the customer page"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": page})
}

// customer [Private]: returns the customer ID of a user, "" before the first payment.
func (m *Module) customer(ctx context.Context, userID string) (string, error) {
	payments, err := m.query(ctx, "WHERE user_id = ? AND customer <> '' ORDER BY CASE WHEN status = 'ended' THEN 1 ELSE 0 END, updated_at DESC", userID)
	if err != nil || len(payments) == 0 {
		return "", err
	}
	return payments[0].Customer, nil
}

// handleWebhook [Route]: POST /api/pay/webhook
func (m *Module) handleWebhook(c *gin.Context) {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "could not read the body"})
		return
	}
	event, err := m.config.Provider.Webhook(c.Request.Header, body)
	if err != nil {
		m.config.Logger.Warn("pay-api: webhook refused", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "webhook refused"})
		return
	}
	// An error makes the provider send the event again.
	if err := m.apply(c.Request.Context(), event); err != nil {
		m.fail(c, "save payment", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// finishReturn [Private]: saves the payment when the webhook did not arrive, then opens ReturnURL.
func (m *Module) finishReturn(c *gin.Context, event Event, err error) {
	ctx := context.WithoutCancel(c.Request.Context())
	if err == nil && event.Ref != "" {
		var saved []Payment
		if saved, err = m.query(ctx, "WHERE ref = ?", event.Ref); err == nil && len(saved) == 0 {
			err = m.apply(ctx, event)
		}
	}
	if err != nil {
		m.config.Logger.Error("pay-api: return from the payment page", "error", err)
	}
	c.Redirect(http.StatusSeeOther, m.config.ReturnURL)
}

// apply [Private]: saves an event, old and unknown events change nothing.
func (m *Module) apply(ctx context.Context, event Event) error {
	if event.Status == "" || event.Ref == "" {
		return nil
	}
	saved, err := m.query(ctx, "WHERE ref = ?", event.Ref)
	if err != nil {
		return err
	}
	payment := Payment{Ref: event.Ref, UserID: event.UserID, Product: event.Product, Customer: event.Customer, Status: event.Status, UpdatedAt: time.Unix(event.At, 0).UTC()}
	if len(saved) == 0 {
		payment.Product = m.productOf(event.Price, payment.Product)
		if event.UserID == "" || event.Product == "" {
			return nil // not sold by this module
		}
		first, err := m.insertFirst(ctx, payment)
		if err != nil {
			return err
		}
		if first != "" {
			cancelled, err := m.cancelSecond(ctx, payment, first)
			if err != nil {
				return err
			}
			if cancelled {
				payment.Status = Ended
			}
			if err := m.insert(ctx, m.config.DB, payment); err != nil || cancelled {
				return err
			}
		}
		return m.changed(ctx, payment)
	}
	old := saved[0]
	// Events can come in the wrong order: ended stays ended, older news is ignored.
	if event.Status != Ended && (old.Status == Ended || event.At < old.UpdatedAt.Unix()) {
		return nil
	}
	payment.UserID, payment.Product = old.UserID, m.productOf(event.Price, old.Product)
	if payment.Customer == "" {
		payment.Customer = old.Customer
	}
	if payment != old {
		// Fails when another event changed the row, then the provider sends this one again.
		changed, err := m.exec(ctx, "UPDATE {t} SET product = ?, status = ?, customer = ?, updated_at = ? WHERE ref = ? AND status = ? AND updated_at = ?",
			payment.Product, string(payment.Status), payment.Customer, event.At, payment.Ref, string(old.Status), old.UpdatedAt.Unix())
		if err != nil {
			return err
		}
		if changed == 0 {
			return errors.New("the payment changed at the same time")
		}
	}
	return m.changed(ctx, payment)
}

// insertFirst [Private]: saves a new payment; when the user has a subscription already it saves nothing and returns the ref of that one.
func (m *Module) insertFirst(ctx context.Context, payment Payment) (first string, err error) {
	if payment.Status == Ended || !m.config.Products[payment.Product].Subscription {
		return "", m.insert(ctx, m.config.DB, payment)
	}
	// One at a time for each user: two webhooks can come in the same moment.
	err = dbtable.Locked(ctx, m.config.DB, m.config.Dialect, m.config.Table+" "+payment.UserID, func(tx dbtable.Conn) error {
		others, err := m.queryIn(ctx, tx, "WHERE user_id = ? AND ref <> ? AND status <> 'ended'", payment.UserID, payment.Ref)
		if err != nil {
			return err
		}
		for _, p := range others {
			if m.conflict(p, payment.Product) {
				first = p.Ref
				return nil
			}
		}
		return m.insert(ctx, tx, payment)
	})
	return first, err
}

// insert [Private]: saves a new payment.
func (m *Module) insert(ctx context.Context, db dbtable.Conn, p Payment) error {
	_, err := db.ExecContext(ctx, m.sql("INSERT INTO {t} (ref, user_id, product, customer, status, updated_at) VALUES (?, ?, ?, ?, ?, ?)"),
		p.Ref, p.UserID, p.Product, p.Customer, string(p.Status), p.UpdatedAt.Unix())
	return err
}

// cancelSecond [Private]: cancels a new subscription when the user has one already, from two open payment pages.
func (m *Module) cancelSecond(ctx context.Context, payment Payment, first string) (cancelled bool, err error) {
	if canceler, ok := m.config.Provider.(Canceler); ok {
		if cancelled, err = canceler.Cancel(ctx, payment.Ref); err != nil {
			return false, fmt.Errorf("pay-api: cancel the second subscription: %w", err)
		}
	}
	m.config.Logger.Error("pay-api: subscription paid twice, pay one back", "user", payment.UserID, "ref", payment.Ref, "first", first, "cancelled", cancelled)
	return cancelled, nil
}

// conflict [Private]: tells if a payment that is not ended forbids a new subscription of the product.
func (m *Module) conflict(p Payment, product string) bool {
	return p.Product == product || !m.config.ManySubscriptions && m.config.Products[p.Product].Subscription
}

// productOf [Private]: returns the subscription with this price, or the current one when no other matches.
func (m *Module) productOf(price, current string) string {
	if price == "" || m.config.Products[current].Price == price {
		return current
	}
	for name, product := range m.config.Products {
		if product.Subscription && product.Price == price {
			return name
		}
	}
	return current
}

// changed [Private]: calls OnChange.
func (m *Module) changed(ctx context.Context, payment Payment) error {
	if m.config.OnChange == nil {
		return nil
	}
	return m.config.OnChange(ctx, payment)
}

// fail [Private]: logs the error and answers 500.
func (m *Module) fail(c *gin.Context, action string, err error) {
	m.config.Logger.Error("pay-api: "+action, "error", err)
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "could not " + action})
}

// query [Private]: reads payments.
func (m *Module) query(ctx context.Context, where string, args ...any) ([]Payment, error) {
	return m.queryIn(ctx, m.config.DB, where, args...)
}

// queryIn [Private]: reads payments in a transaction.
func (m *Module) queryIn(ctx context.Context, db dbtable.Conn, where string, args ...any) ([]Payment, error) {
	rows, err := db.QueryContext(ctx, m.sql("SELECT ref, user_id, product, customer, status, updated_at FROM {t} "+where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	payments := []Payment{}
	for rows.Next() {
		var p Payment
		var updated int64
		if err := rows.Scan(&p.Ref, &p.UserID, &p.Product, &p.Customer, &p.Status, &updated); err != nil {
			return nil, err
		}
		p.UpdatedAt = time.Unix(updated, 0).UTC()
		payments = append(payments, p)
	}
	return payments, rows.Err()
}

// exec [Private]: runs a statement and returns the number of changed rows.
func (m *Module) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := m.config.DB.ExecContext(ctx, m.sql(query), args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// sql [Private]: sets the table name and the placeholders of the database.
func (m *Module) sql(query string) string {
	query = strings.ReplaceAll(query, "{t}", m.config.Table)
	if m.config.Dialect != "postgres" {
		return query
	}
	for n := 1; strings.Contains(query, "?"); n++ {
		query = strings.Replace(query, "?", "$"+strconv.Itoa(n), 1)
	}
	return query
}

// basePath [Private]: returns the address of a router group, "" for the main router.
func basePath(router gin.IRouter) string {
	if group, ok := router.(interface{ BasePath() string }); ok {
		return strings.TrimRight(group.BasePath(), "/")
	}
	return ""
}
