package arbitrage

import "github.com/zeroclap/gembo/internal/domain"

// settings is what an Option configures.
type settings struct {
	policy   domain.QualityPolicy
	identity IdentityRules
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
