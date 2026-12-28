// Package mail sends Vigilum's plain-text emails over SMTP.
package mail

import (
	"context"
	"fmt"
	"net/mail"
	"sync"
	"time"

	"github.com/rs/zerolog"
	gomail "github.com/wneessen/go-mail"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
)

// Message is one plain-text email.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Sender delivers messages. Send returns immediately; delivery happens in the
// background and failures are logged.
type Sender interface {
	Enabled() bool
	Send(msg Message)
}

// New returns an SMTP sender, or a disabled one if SMTP is not configured.
func New(cfg config.SMTPConfig, log zerolog.Logger) (Sender, error) {
	if !cfg.Enabled() {
		return Disabled{}, nil
	}
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("smtp.from: %w", err)
	}
	opts := []gomail.Option{gomail.WithPort(cfg.Port), gomail.WithTimeout(30 * time.Second)}
	switch cfg.Security {
	case "tls":
		opts = append(opts, gomail.WithSSL())
	case "none":
		opts = append(opts, gomail.WithTLSPolicy(gomail.NoTLS))
	default:
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	}
	if cfg.Username != "" {
		opts = append(opts, gomail.WithSMTPAuth(gomail.SMTPAuthAutoDiscover),
			gomail.WithUsername(cfg.Username), gomail.WithPassword(cfg.Password))
	}
	client, err := gomail.NewClient(cfg.Host, opts...)
	if err != nil {
		return nil, fmt.Errorf("smtp: %w", err)
	}
	return &smtpSender{client: client, from: from, log: log.With().Str("component", "mail").Logger()}, nil
}

type smtpSender struct {
	mu     sync.Mutex // the client holds one connection at a time
	client *gomail.Client
	from   *mail.Address
	log    zerolog.Logger
}

func (s *smtpSender) Enabled() bool { return true }

func (s *smtpSender) Send(msg Message) {
	go func() {
		m := gomail.NewMsg()
		if err := m.FromFormat(s.from.Name, s.from.Address); err != nil {
			s.log.Error().Err(err).Msg("Invalid sender address")
			return
		}
		if err := m.To(msg.To); err != nil {
			s.log.Warn().Err(err).Str("to", msg.To).Msg("Invalid recipient address")
			return
		}
		m.Subject(msg.Subject)
		m.SetBodyString(gomail.TypeTextPlain, msg.Body)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.client.DialAndSendWithContext(ctx, m); err != nil {
			s.log.Error().Err(err).Str("subject", msg.Subject).Msg("Sending email failed")
			return
		}
		s.log.Debug().Str("subject", msg.Subject).Msg("Email sent")
	}()
}

// Disabled is used when SMTP is not configured.
type Disabled struct{}

func (Disabled) Enabled() bool { return false }
func (Disabled) Send(Message)  {}

// Recorder keeps messages in memory, for tests.
type Recorder struct {
	mu   sync.Mutex
	Sent []Message
}

func (r *Recorder) Enabled() bool { return true }
func (r *Recorder) Send(msg Message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Sent = append(r.Sent, msg)
}

func (r *Recorder) Last() (Message, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.Sent) == 0 {
		return Message{}, false
	}
	return r.Sent[len(r.Sent)-1], true
}
