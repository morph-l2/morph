package client

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

const resolvedGatewayAppName = "token-price-oracle"

// ResolvedGatewayAuth holds the credentials the internal gateway issues to a caller
// of the resolved price API. The zero value means requests are sent unsigned.
type ResolvedGatewayAuth struct {
	AppID     string
	AccessKey string
	SecretKey string
}

// Enabled reports whether requests are signed.
func (a ResolvedGatewayAuth) Enabled() bool {
	return a != ResolvedGatewayAuth{}
}

// Validate rejects a partially configured credential set.
func (a ResolvedGatewayAuth) Validate() error {
	if a.Enabled() && (a.AppID == "" || a.AccessKey == "" || a.SecretKey == "") {
		return fmt.Errorf("resolved price gateway app ID, access key and secret key must be set together")
	}
	return nil
}

// sign adds the gateway auth headers to req. The signature covers the request path
// as sent, without host or query; the body is not signed.
func (a ResolvedGatewayAuth) sign(req *http.Request) error {
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return fmt.Errorf("failed to generate gateway nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceBytes)
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)

	req.Header.Set("x-upexgw-appname", resolvedGatewayAppName)
	req.Header.Set("x-upexgw-appid", a.AppID)
	req.Header.Set("x-upexgw-timestamp", timestamp)
	req.Header.Set("x-upexgw-nonce", nonce)
	req.Header.Set("x-upexgw-sign", a.signature(req.URL.EscapedPath(), timestamp, nonce))
	return nil
}

// signature returns Hex(HMAC-SHA256(appid+ak+path+timestamp+nonce, sk)).
func (a ResolvedGatewayAuth) signature(path, timestamp, nonce string) string {
	mac := hmac.New(sha256.New, []byte(a.SecretKey))
	mac.Write([]byte(a.AppID + a.AccessKey + path + timestamp + nonce))
	return hex.EncodeToString(mac.Sum(nil))
}
