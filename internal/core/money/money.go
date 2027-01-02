// Package money is ORBIT's bookkeeping layer: obligations backed by an
// append-only event log, payment claims and payee confirmation. It never
// moves money, holds funds or posts ledger entries (D-05).
package money

import (
	"errors"
	"fmt"
	"strings"
)

// Currency is an ISO-style three-letter currency code. v1 is NGN only (D-12,
// D-15); the type keeps the seam visible without building an FX system.
type Currency string

// NGN is the single configured currency for ORBIT v1.
const NGN Currency = "NGN"

// Money is an integer minor-unit amount plus its currency. Amounts are never
// floats and arithmetic beyond comparison is deliberately out of scope.
type Money struct {
	AmountMinor int64    `json:"amount_minor"`
	Currency    Currency `json:"currency"`
}

// ErrInvalidMoney is returned when money is malformed.
var ErrInvalidMoney = errors.New("invalid money")

// New builds a validated Money value.
func New(amountMinor int64, currency Currency) (Money, error) {
	m := Money{AmountMinor: amountMinor, Currency: Currency(strings.ToUpper(strings.TrimSpace(string(currency))))}
	if err := m.Validate(); err != nil {
		return Money{}, err
	}
	return m, nil
}

// Validate checks the minor-unit amount and three-letter currency format.
func (m Money) Validate() error {
	if m.AmountMinor < 0 {
		return fmt.Errorf("%w: amount_minor must not be negative", ErrInvalidMoney)
	}
	if len(m.Currency) != 3 {
		return fmt.Errorf("%w: currency must be three letters", ErrInvalidMoney)
	}
	for _, c := range string(m.Currency) {
		if c < 'A' || c > 'Z' {
			return fmt.Errorf("%w: currency must be three uppercase letters", ErrInvalidMoney)
		}
	}
	return nil
}

// IsPositive reports whether the amount is strictly above zero.
func (m Money) IsPositive() bool { return m.AmountMinor > 0 }

// Equals reports whether two amounts have the same minor units and currency.
func (m Money) Equals(other Money) bool {
	return m.AmountMinor == other.AmountMinor && m.Currency == other.Currency
}
