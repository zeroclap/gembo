package domain

// WaitingOpens is what of a user's can open by itself, once nothing holds it
// (issue #398): what a pause of their trading keeps waiting.
type WaitingOpens struct {
	// Trades are the armed deals that have not expired and have no rules.
	Trades int
	// Entries are the entries by rules that have not ended or expired, those
	// part of which has opened included.
	Entries int
}
