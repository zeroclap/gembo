package config

import (
	"fmt"
	"slices"
	"strings"
)

// inactiveExchanges are the venues whose integration is kept in the repository
// and used by nothing: the owner does not want Gembo to connect to them. Their
// adapters, tests and recordings stay, so that one can be brought back.
//
// A venue here is refused by Load, whatever the YAML or EXCHANGES says, and by
// exchanges.BuildPublicRegistry, and no command links its adapter
// (TestNoCommandLinksAnInactiveAdapter). INACTIVE_EXCHANGES in the Makefile is
// the same list (TestTheMakefileListsTheInactiveExchanges). To bring one back,
// follow "Inactive venues" in AGENTS.md.
var inactiveExchanges = map[string]string{
	"htx":    "under sanctions, owner's decision (issue #244)",
	"kucoin": "under sanctions, owner's decision (issue #242)",
}

// InactiveReason says why a venue may not be used. ok is false for a venue that
// is not switched off.
func InactiveReason(id string) (reason string, ok bool) {
	reason, ok = inactiveExchanges[strings.ToLower(strings.TrimSpace(id))]
	return reason, ok
}

// InactiveExchanges lists the venues that are switched off, in order.
func InactiveExchanges() []string {
	ids := make([]string, 0, len(inactiveExchanges))
	for id := range inactiveExchanges {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// checkInactive refuses a configuration that enables an inactive venue, so that
// a process asked to run one stops and says so.
func checkInactive(cfg *Config) error {
	for _, e := range cfg.Exchanges {
		if reason, off := InactiveReason(e.ID); off && e.Enabled {
			return fmt.Errorf("exchange %s is inactive and cannot be enabled: %s", e.ID, reason)
		}
	}
	return nil
}
