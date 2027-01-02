package storetest

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// PlatformHalts is a store.PlatformHaltStore in memory, holding to the rules of
// the PostgreSQL one: one halt at a time, and every one kept.
type PlatformHalts struct {
	// OnSwitch, when set, receives the kill switch after each change, so that a
	// test can hand it to whatever reads it.
	OnSwitch func(domain.KillSwitch)
	// Waiting is what AllWaitingOpens counts, and Err fails every call.
	Waiting domain.WaitingOpens
	Err     error
	// Emails names the user of an id in the records.
	Emails map[string]string

	mu    sync.Mutex
	halts []domain.PlatformHalt // the latest last
	told  int                   // times users were told
}

var _ store.PlatformHaltStore = (*PlatformHalts)(nil)

// Told is how many times every user was told of a halt, a change or a resume.
func (p *PlatformHalts) Told() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.told
}

// open is the halt that holds, nil while trading is on. The lock is held.
func (p *PlatformHalts) open() *domain.PlatformHalt {
	if n := len(p.halts); n > 0 && p.halts[n-1].EndedAt == nil {
		return &p.halts[n-1]
	}
	return nil
}

func (p *PlatformHalts) tellSwitch() {
	if p.OnSwitch == nil {
		return
	}
	var ks domain.KillSwitch
	if h := p.open(); h != nil {
		ks = domain.KillSwitch{Halted: true, Reason: h.Message, Since: h.StartedAt}
	}
	p.OnSwitch(ks)
}

// CurrentHalt implements store.PlatformHaltStore.
func (p *PlatformHalts) CurrentHalt(context.Context) (*domain.PlatformHalt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return nil, p.Err
	}
	if h := p.open(); h != nil {
		cp := *h
		return &cp, nil
	}
	return nil, nil
}

// StartHalt implements store.PlatformHaltStore.
func (p *PlatformHalts) StartHalt(_ context.Context, n domain.NewHalt, byUserID string) (domain.PlatformHalt, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return domain.PlatformHalt{}, false, p.Err
	}
	if h := p.open(); h != nil {
		return *h, false, nil
	}
	if n.Message == "" {
		n.Message = n.Kind.SuggestedMessage()
	}
	now := time.Now().UTC().Truncate(time.Second)
	h := domain.PlatformHalt{
		ID: "halt-" + strconv.Itoa(len(p.halts)+1), Kind: n.Kind, Source: n.Source, Message: n.Message, Note: n.Note,
		ExpectedBack: n.ExpectedBack, StartedAt: now, StartedBy: p.Emails[byUserID], UpdatedAt: now, UpdatedBy: p.Emails[byUserID],
	}
	p.halts = append(p.halts, h)
	p.told++
	p.tellSwitch()
	return h, true, nil
}

// ChangeHalt implements store.PlatformHaltStore.
func (p *PlatformHalts) ChangeHalt(_ context.Context, c domain.HaltChange, byUserID string) (domain.PlatformHalt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return domain.PlatformHalt{}, p.Err
	}
	h := p.open()
	if h == nil {
		return domain.PlatformHalt{}, store.ErrNotHalted
	}
	if c.Message != nil {
		if h.Message = *c.Message; h.Message == "" {
			h.Message = h.Kind.SuggestedMessage()
		}
	}
	if c.Note != nil {
		h.Note = *c.Note
	}
	switch {
	case c.ClearExpectedBack:
		h.ExpectedBack = nil
	case c.ExpectedBack != nil:
		back := c.ExpectedBack.UTC()
		h.ExpectedBack = &back
	}
	h.UpdatedAt, h.UpdatedBy = time.Now().UTC().Truncate(time.Second), p.Emails[byUserID]
	if c.Notify {
		p.told++
	}
	p.tellSwitch()
	return *h, nil
}

// EndHalt implements store.PlatformHaltStore.
func (p *PlatformHalts) EndHalt(_ context.Context, byUserID string) (*domain.PlatformHalt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return nil, p.Err
	}
	h := p.open()
	if h == nil {
		return nil, nil
	}
	now := time.Now().UTC().Truncate(time.Second)
	h.EndedAt, h.EndedBy = &now, p.Emails[byUserID]
	cp := *h
	p.told++
	p.tellSwitch()
	return &cp, nil
}

// Halts implements store.PlatformHaltStore.
func (p *PlatformHalts) Halts(_ context.Context, limit int) ([]domain.PlatformHalt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return nil, p.Err
	}
	out := slices.Clone(p.halts)
	slices.Reverse(out)
	if out == nil {
		out = []domain.PlatformHalt{}
	}
	return out[:min(len(out), limit)], nil
}

// AllWaitingOpens implements store.PlatformHaltStore.
func (p *PlatformHalts) AllWaitingOpens(context.Context) (domain.WaitingOpens, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Waiting, p.Err
}
