package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"

	"github.com/ricardo-duarte-av/vigilum-web/internal/safehttp"
)

var (
	// ErrGone means the device's registration no longer exists; delete it.
	ErrGone = errors.New("push registration is gone")
	// ErrConfig means the server's own push credentials are wrong.
	ErrConfig = errors.New("push service rejected the server's credentials")
)

// Urgency of a push (RFC 8030); high wakes the device at once.
type Urgency string

const (
	UrgencyHigh   Urgency = "high"
	UrgencyNormal Urgency = "normal"
)

const defaultTTL = 24 * time.Hour

// --- UnifiedPush ---

// UnifiedPush posts encrypted bodies to distributor endpoints (RFC 8030).
type UnifiedPush struct {
	client *http.Client
	vapid  *VAPID
	ua     string
}

// NewUnifiedPush returns a sender. Endpoints are chosen by users, so the
// client refuses private addresses unless allowPrivate is set.
func NewUnifiedPush(vapid *VAPID, allowPrivate bool, userAgent string) *UnifiedPush {
	c := safehttp.NewClient(allowPrivate)
	c.Timeout = 30 * time.Second
	return &UnifiedPush{client: c, vapid: vapid, ua: userAgent}
}

func (u *UnifiedPush) Send(ctx context.Context, endpoint string, body []byte, urgency Urgency) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ErrGone
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(int(defaultTTL.Seconds())))
	req.Header.Set("Urgency", string(urgency))
	req.Header.Set("User-Agent", u.ua)
	if u.vapid != nil {
		auth, err := u.vapid.Authorization(endpoint, time.Now())
		if err != nil {
			return ErrGone
		}
		req.Header.Set("Authorization", auth)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		if errors.Is(err, safehttp.ErrBlockedAddress) {
			return ErrGone
		}
		return safehttp.SimplifyError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return ErrGone
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// The endpoint is bound to another VAPID key: re-registration needed.
		return ErrGone
	}
	return fmt.Errorf("push endpoint answered HTTP %d", resp.StatusCode)
}

// --- FCM ---

// ServiceAccount is the part of a Firebase service-account JSON file that
// Vigilum uses.
type ServiceAccount struct {
	ProjectID    string `json:"project_id"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
}

// LoadServiceAccount reads and checks a service-account JSON file.
func LoadServiceAccount(path string) (*ServiceAccount, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading FCM service account: %w", err)
	}
	var sa ServiceAccount
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, fmt.Errorf("parsing FCM service account: %w", err)
	}
	if sa.ProjectID == "" || sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, errors.New("FCM service account file lacks project_id, client_email or private_key")
	}
	if sa.TokenURI == "" {
		sa.TokenURI = "https://oauth2.googleapis.com/token"
	}
	return &sa, nil
}

// FCM sends data messages through the FCM HTTP v1 API.
type FCM struct {
	ProjectID string
	endpoint  string
	client    *http.Client
}

// NewFCM builds a sender from a service account.
func NewFCM(sa *ServiceAccount) *FCM {
	cfg := &jwt.Config{
		Email:        sa.ClientEmail,
		PrivateKey:   []byte(sa.PrivateKey),
		PrivateKeyID: sa.PrivateKeyID,
		TokenURL:     sa.TokenURI,
		Scopes:       []string{"https://www.googleapis.com/auth/firebase.messaging"},
	}
	base := &http.Client{Timeout: 30 * time.Second}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	return newFCM(sa.ProjectID, "https://fcm.googleapis.com", oauth2.NewClient(ctx, cfg.TokenSource(ctx)))
}

func newFCM(projectID, baseURL string, client *http.Client) *FCM {
	return &FCM{
		ProjectID: projectID,
		endpoint:  strings.TrimRight(baseURL, "/") + "/v1/projects/" + projectID + "/messages:send",
		client:    client,
	}
}

type fcmRequest struct {
	Message fcmMessage `json:"message"`
}

type fcmMessage struct {
	Token   string            `json:"token"`
	Data    map[string]string `json:"data"`
	Android fcmAndroid        `json:"android"`
}

type fcmAndroid struct {
	Priority string `json:"priority"`
	TTL      string `json:"ttl"`
}

type fcmError struct {
	Error struct {
		Code    int    `json:"code"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Details []struct {
			Type      string `json:"@type"`
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

// Send delivers an encrypted body as a data message: {"v": "1", "p":
// base64url(body)}. Nothing readable reaches Google.
func (f *FCM) Send(ctx context.Context, token string, body []byte, urgency Urgency) error {
	priority := "NORMAL"
	if urgency == UrgencyHigh {
		priority = "HIGH"
	}
	msg, _ := json.Marshal(fcmRequest{Message: fcmMessage{
		Token:   token,
		Data:    map[string]string{"v": "1", "p": base64.RawURLEncoding.EncodeToString(body)},
		Android: fcmAndroid{Priority: priority, TTL: strconv.Itoa(int(defaultTTL.Seconds())) + "s"},
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(msg))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return fmt.Errorf("%w: %s", ErrConfig, re.ErrorDescription)
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	var fe fcmError
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&fe)
	code := ""
	for _, d := range fe.Error.Details {
		if d.ErrorCode != "" {
			code = d.ErrorCode
		}
	}
	switch {
	case code == "UNREGISTERED" || resp.StatusCode == http.StatusNotFound:
		return ErrGone
	case code == "SENDER_ID_MISMATCH":
		// The token belongs to another Firebase project.
		return ErrGone
	case code == "INVALID_ARGUMENT" && strings.Contains(strings.ToLower(fe.Error.Message), "registration token"):
		return ErrGone
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || code == "THIRD_PARTY_AUTH_ERROR":
		return fmt.Errorf("%w: %s", ErrConfig, fe.Error.Message)
	}
	return fmt.Errorf("FCM answered HTTP %d %s: %s", resp.StatusCode, code, fe.Error.Message)
}
