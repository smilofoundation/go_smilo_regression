// Package interop has what the specs need to run a go-smilo node next to a go-ethereum node of upstream: a JSON-RPC
// client with the JWT of the Engine API, and the few Engine API calls of a consensus client (build a block on one
// node, give it to the other).
package interop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RPC is a JSON-RPC client. With a secret it signs every call with a JWT, as the Engine API wants.
type RPC struct {
	URL    string
	Secret []byte // nil for the public APIs
	HTTP   *http.Client
}

// NewRPC makes a client; secretHex is the content of a jwt secret file ("" for none).
func NewRPC(url, secretHex string) (*RPC, error) {
	r := &RPC{URL: url, HTTP: &http.Client{Timeout: 30 * time.Second}}
	if secretHex != "" {
		secret, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(secretHex), "0x"))
		if err != nil {
			return nil, fmt.Errorf("jwt secret: %w", err)
		}
		r.Secret = secret
	}
	return r, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// token is a JWT (HS256) with the issued-at claim the Engine API checks.
func (r *RPC) token() string {
	head := b64([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := b64([]byte(fmt.Sprintf(`{"iat":%d}`, time.Now().Unix())))
	mac := hmac.New(sha256.New, r.Secret)
	mac.Write([]byte(head + "." + claims))
	return head + "." + claims + "." + b64(mac.Sum(nil))
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// Call runs a method; result (if not nil) gets the "result" of the answer.
func (r *RPC) Call(ctx context.Context, result interface{}, method string, params ...interface{}) error {
	if params == nil {
		params = []interface{}{}
	}
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.Secret != nil {
		req.Header.Set("Authorization", "Bearer "+r.token())
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: http %d: %s", method, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return fmt.Errorf("%s: %w: %s", method, err, string(data))
	}
	if answer.Error != nil {
		return fmt.Errorf("%s: %w", method, answer.Error)
	}
	if result != nil {
		return json.Unmarshal(answer.Result, result)
	}
	return nil
}
