package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

// VAPID identifies this server to push services (RFC 8292). Distributors
// can restrict an endpoint to the key the app registered it with.
type VAPID struct {
	key     *ecdsa.PrivateKey
	subject string
}

// NewVAPID loads a key from its 32-byte private scalar; subject is a
// contact URL (https: or mailto:).
func NewVAPID(priv []byte, subject string) (*VAPID, error) {
	if len(priv) != 32 {
		return nil, errors.New("VAPID key must be 32 bytes")
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), priv)
	if err != nil {
		return nil, err
	}
	return &VAPID{key: key, subject: subject}, nil
}

// NewVAPIDKey returns a new private key scalar for NewVAPID.
func NewVAPIDKey() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return key.Bytes()
}

// PublicKey is the uncompressed public key, base64url, as apps pass it to
// their push distributor.
func (v *VAPID) PublicKey() string {
	pub, _ := v.key.PublicKey.Bytes()
	return base64.RawURLEncoding.EncodeToString(pub)
}

// Authorization returns the Authorization header value for a push to
// endpoint.
func (v *VAPID) Authorization(endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", errors.New("invalid push endpoint")
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": v.subject,
	})
	signing := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, v.key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return "vapid t=" + signing + "." + base64.RawURLEncoding.EncodeToString(sig) + ", k=" + v.PublicKey(), nil
}
