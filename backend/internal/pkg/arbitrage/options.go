package arbitrage

import (
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// settings is what an Option configures.
type settings struct {
	policy   domain.QualityPolicy
	identity IdentityRules
	history  PaidHistory
}

// PaidHistory says what a funding pair has actually paid, long one leg and
// short the other (issue #170). Calculator asks it for every pair of every
// recompute, so it must answer from memory.
type PaidHistory interface {
	Paid(symbol string, long, short domain.ArbitrageLeg, now time.Time) domain.FundingPaid
}

// Option configures a Calculator or SpreadCalculator.
type Option func(*settings)

// WithQualityPolicy overrides the default quote validity/freshness thresholds.
func WithQualityPolicy(p domain.QualityPolicy) Option {
	return func(s *settings) { s.policy = p }
}

// WithIdentityRules overrides DefaultIdentityRules, which decide whether two
// venues' contracts for a symbol are the same instrument.
func WithIdentityRules(r IdentityRules) Option {
	return func(s *settings) { s.identity = r }
}

// WithFundingHistory has Calculator say what each funding pair has paid.
// Without it, opportunities carry no history. SpreadCalculator ignores it.
func WithFundingHistory(h PaidHistory) Option {
	return func(s *settings) { s.history = h }
}

func applyOptions(opts []Option) settings {
	s := settings{
		policy:   domain.DefaultQualityPolicy(),
		identity: DefaultIdentityRules(),
	}
	for _, o := range opts {
		o(&s)
	}
	return s
}
