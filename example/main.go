// Demo of pay-api: go run ./example, then open http://127.0.0.1:8110
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	payapi "github.com/SORNISITH/pay-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// demoAuth [Private]: everyone is the user "demo", never use it in a real app.
type demoAuth struct{}

func (demoAuth) CurrentUser(*gin.Context) (authapi.User, bool) {
	return authapi.User{ID: "demo", Email: "demo@example.com", Username: "demo"}, true
}
func (demoAuth) InjectUser() gin.HandlerFunc  { return func(*gin.Context) {} }
func (demoAuth) RequireAuth() gin.HandlerFunc { return func(*gin.Context) {} }

// demoProvider [Private]: in-memory stand-in for Stripe/PayPal/PayWay.
type demoProvider struct{}

func (demoProvider) Checkout(_ context.Context, c payapi.Checkout) (string, error) {
	return "/demo-pay?" + url.Values{"price": {c.Product.Price}, "user": {c.UserID}}.Encode(), nil
}

func (demoProvider) Portal(_ context.Context, _, returnURL string) (string, error) {
	return returnURL, nil
}

func (demoProvider) Webhook(_ http.Header, body []byte) (payapi.Event, error) {
	var ev struct {
		Ref     string        `json:"ref"`
		UserID  string        `json:"user_id"`
		Product string        `json:"product"`
		Status  payapi.Status `json:"status"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return payapi.Event{}, err
	}
	return payapi.Event{Ref: ev.Ref, UserID: ev.UserID, Product: ev.Product, Customer: "cus-demo", Status: ev.Status, At: time.Now().Unix()}, nil
}

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})

	pay := payapi.New(payapi.Config{
		Router:    r,
		Auth:      demoAuth{},
		DB:        db,
		Dialect:   "sqlite",
		Provider:  demoProvider{},
		ReturnURL: "http://127.0.0.1:8110/",
		DisableUI: true,
		Products: map[string]payapi.Product{
			"pro": {Price: "price_pro", Subscription: true, Title: "Pro", PriceText: "$9 / month"},
		},
	})
	check(pay.Init())
	r.GET("/demo/report", pay.Require("pro"), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"report": "Pro unlocked"})
	})
	r.GET("/demo-pay", func(c *gin.Context) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(`<!doctype html><html><head><meta charset="utf-8"><title>Demo checkout</title><style>body{margin:0;padding:1.5rem;font:16px/1.5 var(--nz-font,system-ui,sans-serif);background:var(--nz-bg,#f2f2f2);color:var(--nz-text,#222)}button{font:inherit;padding:.5rem .9rem;background:var(--nz-primary,#1f5fa8);color:var(--nz-on-primary,#fff);border:0;border-radius:var(--nz-round,0);cursor:pointer}</style></head><body><h1>Demo Payment Page</h1><p>No real card is charged.</p><button onclick="confirmPay()">Confirm payment</button><script>async function confirmPay(){await fetch('/api/pay/webhook',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({ref:'sub-demo-1',user_id:'demo',product:'pro',status:'active'})});location.href='/'}</script></body></html>`))
	})
	check(r.Run("127.0.0.1:8110"))
}
