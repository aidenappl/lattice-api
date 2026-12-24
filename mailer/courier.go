package mailer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	courier "github.com/aidenappl/courier-go"
	"github.com/aidenappl/lattice-api/env"
)

// The MAIL_PROVIDER values.
const (
	ProviderSMTP    = "smtp"
	ProviderCourier = "courier"
	ProviderBoth    = "both"
)

// ErrSuppressed means Courier refused every recipient (an earlier hard
// bounce or complaint). It is final: retrying sends nothing.
var ErrSuppressed = courier.ErrSuppressed

// Provider is the effective MAIL_PROVIDER; anything unknown is smtp.
func Provider() string {
	switch p := strings.ToLower(strings.TrimSpace(env.MailProvider)); p {
	case ProviderCourier, ProviderBoth:
		return p
	}
	return ProviderSMTP
}

var (
	courierOnce   sync.Once
	courierClient *courier.Client
)

// client is the Courier client, built once. courier-go retries 429 (not a
// daily limit) and 5xx itself, with one Idempotency-Key, so a retried send
// is never delivered twice.
func client() *courier.Client {
	courierOnce.Do(func() {
		courierClient = courier.New(env.LatticeCourierKey, courier.WithBaseURL(env.CourierURL), courier.WithTimeout(15*time.Second))
	})
	return courierClient
}

// sendCourier submits one alert to Courier through the org template
// `generic`, as structured data: every recipient gets their own copy
// (Courier never shows one recipient to another).
func sendCourier(ctx context.Context, cfg *SMTPConfig, e Email) error {
	if env.LatticeCourierKey == "" {
		return errors.New("courier: LATTICE_COURIER_KEY is not set")
	}
	name := cfg.FromName
	if name == "" {
		name = "Lattice"
	}
	_, err := client().Send(ctx, courier.Message{
		From:     env.CourierFrom,
		FromName: name,
		To:       courier.To(splitRecipients(cfg.Recipients)...),
		Template: "generic",
		Data:     e.Data(),
		Tags:     []string{"lattice-alert"},
	})
	if err != nil {
		return fmt.Errorf("courier send: %w", err)
	}
	return nil
}
