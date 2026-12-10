package gembocli

// "positions delete" removes a position that never opened (issue #145).

import (
	"context"
	"fmt"
	"net/http"
)

const deleteDescription = `Remove a pending position, one that never opened. It sends no order and closes
nothing. The API deletes no position of any other status: one that has traded is
ended with "gembo positions close".
`

func (a *app) deletePosition(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("positions delete", "gembo positions delete [-yes] ID", deleteDescription)
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("positions delete", rest)
	if err != nil {
		return err
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if !yes {
		p, err := a.fetchPosition(ctx, id)
		if err != nil {
			return err
		}
		question := fmt.Sprintf("It sends no order and closes nothing.\nDelete position %s (%s, long %s, short %s, %s) on %s?",
			clean(p.ID), clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID), p.Status, a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	if _, err := a.call(ctx, http.MethodDelete, positionPath(id, ""), nil, nil); err != nil {
		return err
	}
	// The API answers with no content, so this is gembo's own result.
	if a.asJSON {
		return a.emit(map[string]any{"position_id": id, "deleted": true})
	}
	a.printf("Deleted position %s on %s. No order was sent.\n", clean(id), a.target)
	return nil
}
