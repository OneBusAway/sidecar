// Package donations implements spec section 11: in-app donations through
// Stripe's PaymentSheet. The Stripe calls sit behind Gateway so the request
// handling and the live/test routing are testable without a network, and
// so the shape of what the app receives is pinned by tests rather than by
// whatever Stripe happens to return.
package donations

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// Amount and contact bounds (SC-04). Every request creates a Stripe
// customer and an intent or subscription, so an unbounded amount range is a
// card-testing tool: carders probe stolen cards with cents-sized charges.
// $1 is below any real donation and above Stripe's own floor; $10,000 is
// far above any in-app donation.
const (
	// MinAmountCents is the smallest donation accepted.
	MinAmountCents = 100
	// MaxAmountCents is the largest donation accepted.
	MaxAmountCents = 1_000_000
	// maxEmailLen is the RFC 5321 path limit.
	maxEmailLen = 254
	// maxNameLen caps the donor name passed to Stripe.
	maxNameLen = 255
)

// Request is the app's POST body (spec section 11): raw JSON, not form.
type Request struct {
	AmountCents int64
	Recurring   bool
	Name        string
	Email       string
	TestMode    bool
}

// Response is what the app decodes (PaymentIntentResponse in the iOS
// client). CustomerID and EphemeralKey are present only for recurring
// donations, where the PaymentSheet manages the customer's payment methods.
type Response struct {
	ClientSecret string `json:"client_secret"`
	CustomerID   string `json:"customer_id,omitempty"`
	EphemeralKey string `json:"ephemeral_key,omitempty"`
	ID           string `json:"id"`
}

// Gateway is the slice of Stripe a donation needs.
type Gateway interface {
	// CreateCustomer creates a customer for this donation and returns its
	// id. Always a new one: the route is unauthenticated, so matching an
	// existing customer by the caller-supplied email would hand whoever
	// typed it that customer's id and an ephemeral key to their saved
	// payment methods.
	CreateCustomer(ctx context.Context, email, name string) (string, error)
	// CreatePaymentIntent returns the client secret of a one-time intent
	// for the customer.
	CreatePaymentIntent(ctx context.Context, customerID string, amountCents int64, receiptEmail string) (string, error)
	// CreateEphemeralKey returns an ephemeral key secret the PaymentSheet
	// uses to act on the customer.
	CreateEphemeralKey(ctx context.Context, customerID string) (string, error)
	// CreateSubscription creates a monthly subscription at amountCents and
	// returns the client secret of its first invoice's payment. On error no
	// subscription is left behind for the customer.
	CreateSubscription(ctx context.Context, customerID string, amountCents int64) (string, error)
}

// ErrTestModeUnavailable is returned for test_mode requests when no test
// gateway is configured.
var ErrTestModeUnavailable = errors.New("donations: test mode requested but no test gateway is configured")

// ErrInvalid marks a request the app should not have sent (400), as opposed
// to a Stripe failure (500 per spec section 11).
var ErrInvalid = errors.New("donations: invalid request")

// Service routes each request to the live or test gateway and runs the
// spec's two flows. NewID supplies the per-request correlation id.
type Service struct {
	Live  Gateway
	Test  Gateway // nil means test_mode requests fail with ErrTestModeUnavailable
	NewID func() string
}

// Create runs one donation request.
func (s *Service) Create(ctx context.Context, req Request) (Response, error) {
	if err := req.Validate(); err != nil {
		return Response{}, err
	}
	if s == nil {
		return Response{}, errors.New("donations: service is nil")
	}
	var gw Gateway
	switch {
	case req.TestMode:
		if s.Test == nil {
			return Response{}, ErrTestModeUnavailable
		}
		gw = s.Test
	case s.Live == nil:
		return Response{}, errors.New("donations: live gateway is not configured")
	default:
		gw = s.Live
	}
	if s.NewID == nil {
		return Response{}, errors.New("donations: NewID is not configured")
	}
	customerID, err := gw.CreateCustomer(ctx, req.Email, req.Name)
	if err != nil {
		return Response{}, fmt.Errorf("donations: customer: %w", err)
	}
	resp := Response{ID: s.NewID()}
	if !req.Recurring {
		resp.ClientSecret, err = gw.CreatePaymentIntent(ctx, customerID, req.AmountCents, req.Email)
		if err != nil {
			return Response{}, fmt.Errorf("donations: payment intent: %w", err)
		}
		return resp, nil
	}
	resp.CustomerID = customerID
	resp.EphemeralKey, err = gw.CreateEphemeralKey(ctx, customerID)
	if err != nil {
		return Response{}, fmt.Errorf("donations: ephemeral key: %w", err)
	}
	resp.ClientSecret, err = gw.CreateSubscription(ctx, customerID, req.AmountCents)
	if err != nil {
		return Response{}, fmt.Errorf("donations: subscription: %w", err)
	}
	return resp, nil
}

// Validate reports ErrInvalid for a request the app should not have sent.
func (r Request) Validate() error {
	switch {
	case r.AmountCents < MinAmountCents || r.AmountCents > MaxAmountCents:
		return fmt.Errorf("%w: donation_amount_in_cents must be between %d and %d", ErrInvalid, MinAmountCents, MaxAmountCents)
	case strings.TrimSpace(r.Email) == "":
		return fmt.Errorf("%w: email is required", ErrInvalid)
	case !validEmail(r.Email):
		return fmt.Errorf("%w: email is not a valid address", ErrInvalid)
	case len(r.Name) > maxNameLen:
		return fmt.Errorf("%w: name is too long (maximum is %d characters)", ErrInvalid, maxNameLen)
	}
	return nil
}

// validEmail accepts exactly one bare addr-spec ("jane@example.com"): no
// display name, no list, at most maxEmailLen bytes.
func validEmail(s string) bool {
	if len(s) > maxEmailLen {
		return false
	}
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Name == "" && addr.Address == s
}
