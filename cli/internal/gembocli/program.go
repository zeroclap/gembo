package gembocli

import "context"

// This package is two command lines (issue #401): gembo, the users', a client of
// the trading API, and gembo-admin, staff's, a client of the admin API. They
// share the client, the sign-in, the named APIs and how things are printed. Each
// has commands of its own and keeps files of its own, so that what one is set to
// send to is nothing to the other.
type program struct {
	// name is what it is run as, in every message and hint.
	name string
	// usage is the help of the whole program.
	usage string
	// sessions and config are its files in the config directory.
	sessions, config string
	// admin is that it speaks to the admin API alone.
	admin bool
	// commands is every command it has.
	commands map[string]command
}

// command runs one command with what follows it on the command line.
type command func(a *app, ctx context.Context, args []string) error

func gemboProgram() *program {
	return &program{
		name: "gembo", usage: usageText,
		sessions: sessionsFileName, config: configFileName,
		commands: map[string]command{
			"accounts":      (*app).accounts,
			"api":           (*app).apiCommand,
			"auth":          (*app).auth,
			"balances":      (*app).balances,
			"credentials":   (*app).credentials,
			"deals":         (*app).deals,
			"exchanges":     (*app).exchanges,
			"flatten":       (*app).flatten,
			"funding-rates": (*app).fundingRates,
			"guard":         (*app).guard,
			"health":        (*app).health,
			"help":          (*app).help,
			"markets":       (*app).markets,
			"notifications": (*app).notifications,
			"opportunities": (*app).opportunities,
			"pnl":           (*app).pnl,
			"positions":     (*app).positions,
			"rebalance":     (*app).rebalance,
			"rules":         (*app).rules,
			"tickers":       (*app).tickers,
			"trading":       (*app).trading,
			"transfers":     (*app).transfers,
			"wallets":       (*app).wallets,

			// Staff's, which gembo had and now only says where they are.
			"flush":  movedToAdmin("flush"),
			"halt":   movedToAdmin("halt"),
			"resume": movedToAdmin("resume"),
		},
	}
}

func adminProgram() *program {
	return &program{
		name: "gembo-admin", usage: adminUsageText,
		sessions: adminSessionsFileName, config: adminConfigFileName,
		admin: true,
		commands: map[string]command{
			"api":    (*app).apiCommand,
			"auth":   (*app).auth,
			"flush":  (*app).flush,
			"guard":  (*app).adminGuard,
			"halt":   (*app).halt,
			"health": (*app).adminHealth,
			"help":   (*app).help,
			"resume": (*app).resume,
		},
	}
}

func (a *app) help(context.Context, []string) error {
	a.print(a.prog.usage)
	return nil
}
