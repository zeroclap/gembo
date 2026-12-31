// Package exchanges provides the top-level wiring for exchange adapters.
// It imports both the base interfaces and all concrete adapter packages,
// making it the sole place where exchange construction is centralised.
package exchanges

import (
	"fmt"
	"log/slog"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	asterex "github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	binanceex "github.com/zeroclap/gembo/internal/exchanges/binance"
	bitgetex "github.com/zeroclap/gembo/internal/exchanges/bitget"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
	gateex "github.com/zeroclap/gembo/internal/exchanges/gate"
	hyperliquidex "github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	okxex "github.com/zeroclap/gembo/internal/exchanges/okx"
	whitebitex "github.com/zeroclap/gembo/internal/exchanges/whitebit"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// BuildPublicRegistry constructs a base.Registry populated with all enabled
// exchanges from cfg, configured for public data collection only (no credentials).
// A venue that is switched off (config.InactiveReason) is never in it, whoever
// built cfg.
func BuildPublicRegistry(cfg *config.Config, logger *slog.Logger) *base.Registry {
	cfg = withoutInactive(cfg, logger)
	// Always (nil, false) unless built with the e2ereplay tag; see replay_off.go.
	if reg, ok := replayRegistry(cfg, logger); ok {
		return reg
	}
	reg := base.NewRegistry()
	for _, ecfg := range cfg.Exchanges {
		if !ecfg.Enabled {
			continue
		}
		switch ecfg.ID {
		case "aster":
			opts := asterPublicOpts(ecfg)
			reg.Register(asterex.New(logger, opts...))
		case "bitget":
			opts := bitgetPublicOpts(ecfg)
			reg.Register(bitgetex.New(logger, opts...))
		case "bybit":
			opts := bybitPublicOpts(ecfg)
			reg.Register(bybitex.New(logger, opts...))
		case "okx":
			opts := okxPublicOpts(ecfg)
			reg.Register(okxex.New(logger, opts...))
		case "gate":
			opts := gatePublicOpts(ecfg)
			reg.Register(gateex.New(logger, opts...))
		case "binance":
			opts := binancePublicOpts(ecfg)
			reg.Register(binanceex.New(logger, opts...))
		case "hyperliquid":
			opts := hyperliquidPublicOpts(ecfg)
			reg.Register(hyperliquidex.New(logger, opts...))
		case "whitebit":
			opts := whitebitPublicOpts(ecfg)
			reg.Register(whitebitex.New(logger, opts...))
		default:
			logger.Warn("unknown exchange in config", "id", ecfg.ID)
		}
	}
	return reg
}

// withoutInactive is cfg without the inactive venues it enables. config.Load
// refuses them already; this is for a config made in code.
func withoutInactive(cfg *config.Config, logger *slog.Logger) *config.Config {
	own := *cfg
	own.Exchanges = nil
	for _, ecfg := range cfg.Exchanges {
		if reason, off := config.InactiveReason(ecfg.ID); off {
			if ecfg.Enabled {
				logger.Error("exchange is inactive, not registered", "exchange", ecfg.ID, "reason", reason)
			}
			continue
		}
		own.Exchanges = append(own.Exchanges, ecfg)
	}
	return &own
}

// NewPrivateExchangeFromCredential constructs a PrivateExchange from a stored
// credential, behind the order guard (issue #66): every order and margin call
// goes through guard. A process that only reads passes nil, and its client
// sends nothing. Returns an error for unsupported or misconfigured exchanges.
func NewPrivateExchangeFromCredential(logger *slog.Logger, cred domain.ExchangeCredential, guard *orderguard.Guard) (base.PrivateExchange, error) {
	adapter, err := newPrivateAdapter(logger, cred)
	if err != nil {
		return nil, err
	}
	return orderguard.Wrap(adapter, guard), nil
}

// newPrivateAdapter is the unguarded adapter. Only
// NewPrivateExchangeFromCredential, which puts the guard around it,
// NewAccountReader, which shows its reads alone, and NewInternalMover, which
// shows its moves alone behind the transfer guard, call it.
func newPrivateAdapter(logger *slog.Logger, cred domain.ExchangeCredential) (base.PrivateExchange, error) {
	switch cred.ExchangeID {
	case "aster":
		return asterex.New(logger,
			asterex.WithAPIKey(cred.APIKey),
			asterex.WithSecret(cred.APISecret),
		), nil
	case "binance":
		return binanceex.New(logger,
			binanceex.WithAPIKey(cred.APIKey),
			binanceex.WithSecret(cred.APISecret),
		), nil
	case "bybit":
		return bybitex.New(logger,
			bybitex.WithAPIKey(cred.APIKey),
			bybitex.WithSecret(cred.APISecret),
		), nil
	case "hyperliquid":
		return hyperliquidex.New(logger,
			hyperliquidex.WithAPIKey(cred.APIKey),
			hyperliquidex.WithSecret(cred.APISecret),
		), nil
	case "okx":
		if cred.Passphrase == "" {
			return nil, fmt.Errorf("okx credential %s requires passphrase", cred.ID)
		}
		return okxex.New(logger,
			okxex.WithAPIKey(cred.APIKey),
			okxex.WithSecret(cred.APISecret),
			okxex.WithPassphrase(cred.Passphrase),
		), nil
	case "whitebit":
		return whitebitex.New(logger,
			whitebitex.WithAPIKey(cred.APIKey),
			whitebitex.WithSecret(cred.APISecret),
		), nil
	default:
		return nil, fmt.Errorf("exchange %s is not supported for private collection", cred.ExchangeID)
	}
}

// — helpers — keep the switch arms readable.

func asterPublicOpts(e config.ExchangeCfg) []asterex.Option {
	var opts []asterex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, asterex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, asterex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func bitgetPublicOpts(e config.ExchangeCfg) []bitgetex.Option {
	var opts []bitgetex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, bitgetex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, bitgetex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func bybitPublicOpts(e config.ExchangeCfg) []bybitex.Option {
	var opts []bybitex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, bybitex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, bybitex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func okxPublicOpts(e config.ExchangeCfg) []okxex.Option {
	var opts []okxex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, okxex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, okxex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func gatePublicOpts(e config.ExchangeCfg) []gateex.Option {
	var opts []gateex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, gateex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, gateex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func hyperliquidPublicOpts(e config.ExchangeCfg) []hyperliquidex.Option {
	var opts []hyperliquidex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, hyperliquidex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, hyperliquidex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func binancePublicOpts(e config.ExchangeCfg) []binanceex.Option {
	var opts []binanceex.Option
	if e.BookConnectionBudget > 0 {
		opts = append(opts, binanceex.WithBookConnectionBudget(e.BookConnectionBudget))
	}
	if e.FundingPollInterval > 0 {
		opts = append(opts, binanceex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, binanceex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}

func whitebitPublicOpts(e config.ExchangeCfg) []whitebitex.Option {
	var opts []whitebitex.Option
	if e.FundingPollInterval > 0 {
		opts = append(opts, whitebitex.WithFundingPollInterval(e.FundingPollInterval))
	}
	if e.MarketsPollInterval > 0 {
		opts = append(opts, whitebitex.WithMarketsPollInterval(e.MarketsPollInterval))
	}
	return opts
}
