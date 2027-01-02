package domain

import "time"

// HaltKind is why the platform is halted, as its users are told (issue #398).
type HaltKind string

// The kinds of a halt.
const (
	HaltMaintenance HaltKind = "maintenance"
	HaltIncident    HaltKind = "incident"
)

// Valid says whether k is a kind of halt.
func (k HaltKind) Valid() bool { return k == HaltMaintenance || k == HaltIncident }

// SuggestedMessage is what users are told of a halt of this kind whose writer
// gave no message: writing one never delays a halt.
func (k HaltKind) SuggestedMessage() string {
	if k == HaltMaintenance {
		return "Gembo is under maintenance."
	}
	return "We are looking into a problem with trading."
}

// GuardHaltMessage is what users are told when the order guard halts by itself.
// What it found is in the halt's note, which staff alone read.
const GuardHaltMessage = "Trading was halted automatically by a safety limit."

// HaltSource is who started a halt.
type HaltSource string

// The sources of a halt.
const (
	HaltByStaff HaltSource = "staff"
	HaltByGuard HaltSource = "guard" // the order guard's daily loss cap
	// HaltByUnknown is a halt that was on with no record of it: one set by a
	// release that kept none.
	HaltByUnknown HaltSource = "unknown"
)

// The most a halt's texts may hold, in bytes.
const (
	MaxHaltMessage = 500
	MaxHaltNote    = 2000
)

// PlatformHalt is one halt of the whole platform, the one that holds or a past
// one (issue #398). It is served to staff alone, by the admin API: a user is
// told its HaltNotice and its notifications, and never the note or who.
type PlatformHalt struct {
	ID      string     `json:"id"`
	Kind    HaltKind   `json:"kind"`
	Source  HaltSource `json:"source"`
	Message string     `json:"message"`
	// Note is staff's own.
	Note         string     `json:"note"`
	ExpectedBack *time.Time `json:"expected_back"`
	// The times, and the email of the member of staff behind each: empty when
	// the order guard did it, and when the user is gone.
	StartedAt time.Time  `json:"started_at"`
	StartedBy string     `json:"started_by"`
	UpdatedAt time.Time  `json:"updated_at"`
	UpdatedBy string     `json:"updated_by"`
	EndedAt   *time.Time `json:"ended_at"`
	EndedBy   string     `json:"ended_by"`
}

// HaltNotice is what a user is told of the halt that holds (issue #398): never
// the note, who halted or a figure.
type HaltNotice struct {
	Kind    HaltKind  `json:"kind"`
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
	// ExpectedBack is when trading is expected back, null when nobody said.
	ExpectedBack *time.Time `json:"expected_back"`
}

// Notice is what a user is told of h.
func (h PlatformHalt) Notice() HaltNotice {
	return HaltNotice{Kind: h.Kind, Message: h.Message, Since: h.StartedAt, ExpectedBack: h.ExpectedBack}
}

// NewHalt is what a halt starts with.
type NewHalt struct {
	Kind         HaltKind
	Source       HaltSource
	Message      string // empty for the kind's suggested one
	Note         string
	ExpectedBack *time.Time
}

// HaltChange changes the halt that holds. A nil field is left as it is.
type HaltChange struct {
	Message *string
	Note    *string
	// ExpectedBack sets the time trading is expected back, and ClearExpectedBack
	// takes it away.
	ExpectedBack      *time.Time
	ClearExpectedBack bool
	// Notify tells every user again.
	Notify bool
}

// WaitingOpens is what of one user's, or of all users', can open by itself, once
// nothing holds it (issue #398): what a halt keeps waiting.
type WaitingOpens struct {
	// Trades are the armed deals that have not expired and have no rules.
	Trades int
	// Entries are the entries by rules that have not ended or expired, those
	// part of which has opened included.
	Entries int
}
