package payapi

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPayWaySplit(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	account, code := "", "200"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		sealed, _ := base64.StdEncoding.DecodeString(in["merchant_auth"])
		var text []byte
		for ; len(sealed) >= 128; sealed = sealed[128:] {
			part, err := rsa.DecryptPKCS1v15(nil, key, sealed[:128])
			if err != nil {
				t.Error(err)
			}
			text = append(text, part...)
		}
		var auth struct {
			Shop  string `json:"mc_id"`
			Payee string `json:"payee"`
		}
		if json.Unmarshal(text, &auth) != nil || auth.Shop != "shop" || in["hash"] != payWayMAC(in["request_time"], in["merchant_auth"]) {
			t.Error(in, string(text))
		}
		account = auth.Payee
		fmt.Fprintf(w, `{"data":{"name":"ANN"},"status":{"code":%q,"message":"m"}}`, code)
	}))
	defer server.Close()

	text := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	p := PayWay{MerchantID: "shop", Key: "key_x", API: server.URL, Account: "111"}
	if p.Splits() || p.Check() == nil {
		t.Error("no PublicKey works")
	}
	for _, p.PublicKey = range []string{text, strings.ReplaceAll(text, "\n", `\n`), base64.StdEncoding.EncodeToString(der)} {
		if err := p.Check(); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("9", 120) // more than one block
	if name, err := p.AddPayee(t.Context(), long); err != nil || name != "ANN" || account != long {
		t.Error(name, account, err)
	}
	code = "PTL148"
	if _, err := p.AddPayee(t.Context(), "222"); err != nil {
		t.Error("added before: ", err)
	}
	code = "PTL134"
	if _, err := p.AddPayee(t.Context(), "222"); !errors.Is(err, ErrPayee) {
		t.Error(err)
	}
	code = "PTL02"
	if _, err := p.AddPayee(t.Context(), "222"); err == nil || errors.Is(err, ErrPayee) {
		t.Error(err)
	}

	split := func(price string, shares ...Share) (string, error) {
		page, err := p.Checkout(t.Context(), Checkout{UserID: "eve", Name: "x", Product: Product{Price: price}, Shares: shares})
		if err != nil {
			return "", err
		}
		u, _ := url.Parse(page)
		if form := u.Query(); form.Get("hash") != p.formHash(form) {
			t.Error("wrong hash")
		}
		out, _ := base64.StdEncoding.DecodeString(u.Query().Get("payout"))
		return string(out), nil
	}
	for _, c := range []struct{ price, share, want string }{
		{"100.10 USD", "97.13 USD", `[{"acc":"222","amt":97.13},{"acc":"111","amt":2.97}]`},
		{"40000 KHR", "38800 KHR", `[{"acc":"222","amt":38800},{"acc":"111","amt":1200}]`},
		{"5.00 USD", "5.00 USD", `[{"acc":"222","amt":5.00}]`},
		{"5.00 USD", "5.01 USD", ""}, {"5.00 USD", "4 KHR", ""}, {"5.00 USD", "0.00 USD", ""},
	} {
		if got, err := split(c.price, Share{"222", c.share}); got != c.want || (err != nil) != (c.want == "") {
			t.Error(c, got, err)
		}
	}
	if got, err := split("5.00 USD"); got != "" || err != nil {
		t.Error(got, err)
	}
	for _, other := range []Provider{Stripe{}, PayPal{}} {
		if _, err := other.Checkout(t.Context(), Checkout{Shares: []Share{{"222", "1.00 USD"}}}); !errors.Is(err, errShares) {
			t.Errorf("%T takes the part of the seller: %v", other, err)
		}
	}
}
