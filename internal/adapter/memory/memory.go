// Package memory implementa as portas de persistência em memória: usada nos testes e no modo demo sem banco.
package memory

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

type Consents struct {
	mu   sync.RWMutex
	data map[shared.ConsentID]consent.Consent
}

func NewConsents() *Consents { return &Consents{data: map[shared.ConsentID]consent.Consent{}} }

func clone(c consent.Consent) consent.Consent {
	c.History = slices.Clone(c.History)
	c.Permissions = slices.Clone(c.Permissions)
	return c
}

func (r *Consents) Save(_ context.Context, c consent.Consent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data[c.ID] = clone(c)
	return nil
}

func (r *Consents) FindByID(_ context.Context, id shared.ConsentID) (*consent.Consent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.data[id]
	if !ok {
		return nil, nil
	}
	c = clone(c)
	return &c, nil
}

func (r *Consents) FindByOwner(_ context.Context, owner shared.CPF) ([]consent.Consent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []consent.Consent
	for _, c := range r.data {
		if c.Owner == owner {
			out = append(out, clone(c))
		}
	}
	slices.SortFunc(out, func(a, b consent.Consent) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (r *Consents) FindOpen(_ context.Context, limit int) ([]consent.Consent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []consent.Consent
	for _, c := range r.data {
		if c.Status != consent.Rejected {
			out = append(out, clone(c))
		}
	}
	slices.SortFunc(out, func(a, b consent.Consent) int { return a.StatusUpdatedAt.Compare(b.StatusUpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type Sessions struct {
	mu   sync.Mutex
	data map[string]auth.Session
}

func NewSessions() *Sessions { return &Sessions{data: map[string]auth.Session{}} }

func (r *Sessions) Save(_ context.Context, s auth.Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data[s.State] = s
	return nil
}

func (r *Sessions) Consume(_ context.Context, state string) (*auth.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.data[state]
	if !ok || s.Purpose != auth.DataSharing {
		return nil, nil
	}
	delete(r.data, state)
	return &s, nil
}

func (r *Sessions) DeleteOlderThan(_ context.Context, limit time.Time) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for k, s := range r.data {
		if s.CreatedAt.Before(limit) {
			delete(r.data, k)
			n++
		}
	}
	return n, nil
}

// Vault guarda os tokens em memória (já cifrados pelo chamador, se quiser) — para testes basta o TokenSet.
type Vault struct {
	mu   sync.Mutex
	data map[shared.ConsentID]auth.TokenSet
}

func NewVault() *Vault { return &Vault{data: map[shared.ConsentID]auth.TokenSet{}} }

func (v *Vault) Store(_ context.Context, id shared.ConsentID, t auth.TokenSet) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.data[id] = t
	return nil
}

func (v *Vault) Find(_ context.Context, id shared.ConsentID) (*auth.TokenSet, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t, ok := v.data[id]
	if !ok {
		return nil, nil
	}
	return &t, nil
}

func (v *Vault) Delete(_ context.Context, id shared.ConsentID) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.data, id)
	return nil
}
