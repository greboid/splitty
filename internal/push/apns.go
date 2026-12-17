package push

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config identifies the app and the key its notifications are signed with.
type Config struct {
	Key         string // the .p8 key, or the path of a file holding it
	KeyID       string
	TeamID      string
	Topic       string // the app's bundle ID as installed
	Environment string // "development" or "production"
}

var hosts = map[string]string{
	"development": "https://api.sandbox.push.apple.com",
	"production":  "https://api.push.apple.com",
}

const (
	// Apple rejects provider tokens older than an hour, and refuses new ones
	// issued more often than every 20 minutes.
	providerTokenLife = 50 * time.Minute
	// How long Apple keeps trying a device that is offline.
	deliveryWindow = 24 * time.Hour
)

// errUnregistered means the device token will never work again.
var errUnregistered = errors.New("device is no longer registered")

type client struct {
	http   *http.Client
	host   string
	keyID  string
	teamID string
	topic  string
	key    *ecdsa.PrivateKey

	mu       sync.Mutex
	token    string
	issuedAt time.Time
}

func newClient(cfg Config) (*client, error) {
	for flag, value := range map[string]string{
		"apns-key-id": cfg.KeyID, "apns-team-id": cfg.TeamID, "apns-topic": cfg.Topic,
	} {
		if value == "" {
			return nil, fmt.Errorf("-apns-key needs -%s as well", flag)
		}
	}
	host, ok := hosts[cfg.Environment]
	if !ok {
		return nil, fmt.Errorf("unsupported -apns-environment %q (want development or production)", cfg.Environment)
	}
	key, err := parseKey(cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("-apns-key: %w", err)
	}
	return &client{
		http: &http.Client{Timeout: 15 * time.Second},
		host: host, keyID: cfg.KeyID, teamID: cfg.TeamID, topic: cfg.Topic, key: key,
	}, nil
}

func parseKey(value string) (*ecdsa.PrivateKey, error) {
	data := []byte(value)
	if !strings.Contains(value, "-----BEGIN") {
		var err error
		if data, err = os.ReadFile(value); err != nil {
			return nil, err
		}
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("not a PEM key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return key, nil
}

// providerToken returns the signed JWT that authenticates this server.
func (c *client) providerToken(now time.Time) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && now.Sub(c.issuedAt) < providerTokenLife {
		return c.token, nil
	}
	header, err := json.Marshal(map[string]string{"alg": "ES256", "kid": c.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"iss": c.teamID, "iat": now.Unix()})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, c.key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	c.token, c.issuedAt = signed+"."+enc.EncodeToString(sig), now
	return c.token, nil
}

// send delivers one notification, or returns errUnregistered when the device
// token should be forgotten.
func (c *client) send(ctx context.Context, device string, payload []byte) error {
	now := time.Now()
	token, err := c.providerToken(now)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.host+"/3/device/"+device, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "bearer "+token)
	req.Header.Set("Apns-Topic", c.topic)
	req.Header.Set("Apns-Push-Type", "alert")
	req.Header.Set("Apns-Expiration", strconv.FormatInt(now.Add(deliveryWindow).Unix(), 10))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var body struct {
		Reason string `json:"reason"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode == http.StatusGone || body.Reason == "BadDeviceToken" {
		return fmt.Errorf("%w: %s", errUnregistered, cmp.Or(body.Reason, resp.Status))
	}
	return fmt.Errorf("APNs answered %s: %s", resp.Status, body.Reason)
}
