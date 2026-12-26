package payapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// payWayPart [Private]: one line of the split of a payment.
type payWayPart struct {
	Account string      `json:"acc"`
	Amount  json.Number `json:"amt"`
}

// payout [Private]: writes how PayWay splits a payment, "" without shares; PayWay wants the whole amount in the parts.
func (p PayWay) payout(price string, shares []Share) (string, error) {
	if len(shares) == 0 {
		return "", nil
	}
	if !p.Splits() {
		return "", errors.New("payway: Shares need PublicKey and Account")
	}
	left, currency, err := hundredths(price)
	if err != nil {
		return "", err
	}
	parts := make([]payWayPart, 0, len(shares)+1)
	for _, share := range shares {
		amount, same, err := hundredths(share.Price)
		if err != nil {
			return "", err
		}
		if share.Account == "" || amount <= 0 || same != currency {
			return "", fmt.Errorf("payway: wrong share %q of %q", share.Price, price)
		}
		text, _, _ := strings.Cut(share.Price, " ")
		parts, left = append(parts, payWayPart{share.Account, json.Number(text)}), left-amount
	}
	if left < 0 {
		return "", errors.New("payway: the shares are more than the payment")
	}
	if left > 0 {
		text := strconv.FormatFloat(float64(left)/100, 'f', 2, 64)
		if currency == "KHR" {
			text = strconv.FormatInt(left/100, 10)
		}
		parts = append(parts, payWayPart{p.Account, json.Number(text)})
	}
	source, err := json.Marshal(parts)
	return base64.StdEncoding.EncodeToString(source), err
}

// hundredths [Private]: reads "9.99 USD" as 999 and "USD".
func hundredths(price string) (int64, string, error) {
	if !payWayPrice.MatchString(price) {
		return 0, "", fmt.Errorf(`payway: %q must look like "9.99 USD" or "40000 KHR"`, price)
	}
	text, currency, _ := strings.Cut(price, " ")
	amount, err := strconv.ParseFloat(text, 64)
	return int64(math.Round(amount * 100)), currency, err
}

var keyLines = regexp.MustCompile(`-----[^-]+-----|\\n|\s`)

// publicKey [Private]: reads the RSA key of ABA, with or without its first and last line.
func (p PayWay) publicKey() (*rsa.PublicKey, error) {
	source, err := base64.StdEncoding.DecodeString(keyLines.ReplaceAllString(p.PublicKey, ""))
	if err != nil {
		return nil, fmt.Errorf("pay-api: PayWay PublicKey: %w", err)
	}
	if key, err := x509.ParsePKCS1PublicKey(source); err == nil {
		return key, nil
	}
	found, err := x509.ParsePKIXPublicKey(source)
	if err != nil {
		return nil, fmt.Errorf("pay-api: PayWay PublicKey: %w", err)
	}
	key, ok := found.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("pay-api: PayWay PublicKey is not an RSA key")
	}
	return key, nil
}

// ErrPayee [Public]: PayWay does not take this account for Shares.
var ErrPayee = errors.New("payway: this account cannot get money")

// AddPayee [Public]: allows an ABA account or merchant ID in Checkout.Shares and returns the name of its owner, "" when it was added before.
func (p PayWay) AddPayee(ctx context.Context, account string) (string, error) {
	key, err := p.publicKey()
	if err != nil {
		return "", err
	}
	source, err := json.Marshal(map[string]string{"mc_id": p.MerchantID, "payee": account})
	if err != nil {
		return "", err
	}
	var sealed []byte
	for size := key.Size() - 11; len(source) > 0; {
		n := min(size, 117, len(source))
		part, err := rsa.EncryptPKCS1v15(rand.Reader, key, source[:n])
		if err != nil {
			return "", err
		}
		sealed, source = append(sealed, part...), source[n:]
	}
	now, auth := time.Now().UTC().Format("20060102150405"), base64.StdEncoding.EncodeToString(sealed)
	body, err := json.Marshal(map[string]string{"request_time": now, "merchant_id": p.MerchantID, "merchant_auth": auth, "hash": p.sign(now + auth)})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api()+"/api/merchant-portal/merchant-access/whitelist-account/add-whitelist-payout", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var out struct {
		Data   json.RawMessage `json:"data"`
		Status struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("payway %d: %w", response.StatusCode, err)
	}
	switch code := fmt.Sprint(out.Status.Code); code {
	case "200", "00", "0":
		var payee struct{ Name string }
		err := json.Unmarshal(out.Data, &payee)
		return payee.Name, err
	case "PTL148": // added before
		return "", nil
	case "PTL25", "PTL134", "PTL146", "PTL147":
		return "", fmt.Errorf("%w: %s", ErrPayee, out.Status.Message)
	default:
		return "", fmt.Errorf("payway %d: code %s: %s", response.StatusCode, code, out.Status.Message)
	}
}
