package gembocli

import (
	"context"
	"fmt"
	"slices"
)

// movedToAdmin is a staff command that gembo no longer has (issue #401). It
// reads no flag, asks nothing of any API, and says what to run instead. These go
// after one release.
func movedToAdmin(name string) command {
	return func(_ *app, _ context.Context, args []string) error {
		run := name
		if name == "halt" && len(args) > 0 && slices.Contains([]string{"change", "show", "history"}, args[0]) {
			run += " " + args[0]
		}
		var own string
		switch name {
		case "halt":
			own = "\nTo stop only your own trading: gembo trading pause."
		case "resume":
			own = "\nTo end the pause of your own trading: gembo trading resume."
		}
		return fmt.Errorf("nothing was sent: %q is staff's, and is gembo-admin's now, a program of its own. "+
			"Run \"gembo-admin %s\", after naming the admin API (\"gembo-admin api add NAME URL\", "+
			"\"gembo-admin api use NAME\") and signing in to it (\"gembo-admin auth login\").%s", "gembo "+run, run, own)
	}
}
