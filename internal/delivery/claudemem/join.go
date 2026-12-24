package claudemem

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

const pairingLives = time.Minute

// pairing is a device that showed an invite and will soon ask for its token.
type pairing struct {
	secret  string
	invite  string
	expires time.Time
}

type pairings struct {
	mu   sync.Mutex
	byID map[string]pairing
}

func (p *pairings) add(id string, added pairing) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID == nil {
		p.byID = map[string]pairing{}
	}
	for old, held := range p.byID {
		if held.expires.Before(time.Now()) {
			delete(p.byID, old)
		}
	}
	p.byID[id] = added
}

// take returns a pairing once.
func (p *pairings) take(id, secret string) (pairing, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	held, ok := p.byID[id]
	if !ok || held.secret != secret || held.expires.Before(time.Now()) {
		return pairing{}, false
	}
	delete(p.byID, id)
	return held, true
}

// The client accepts nothing but lower-case hex of these lengths.
func randomHex(bytes int) string {
	token := make([]byte, bytes)
	_, _ = rand.Read(token) // It never fails: the program stops when the system has no randomness.
	return hex.EncodeToString(token)
}

// Invite stores a new invite and returns the link that carries it.
func Invite(ctx context.Context, store *postgres.Store, publicURL string, member memory.Member) (string, error) {
	token := rand.Text()
	if err := store.Invite(ctx, member, token); err != nil {
		return "", err
	}
	return publicURL + "/teambrain/app#invite=" + token, nil
}

func (s *Server) startPairing(r *http.Request) (any, error) {
	body, err := read(r, maxPairingBytes)
	if err != nil {
		return nil, err
	}
	asked, err := decode[struct {
		Invite string `json:"team_invite"`
	}](body)
	if err != nil {
		return nil, err
	}
	err = s.store.CheckInvite(r.Context(), asked.Invite)
	if errors.Is(err, memory.ErrInvite) {
		return nil, refusalError{http.StatusGone, map[string]string{"message": "This invite is not valid. Ask for a new one."}}
	}
	if err != nil {
		return nil, err
	}
	id, secret := randomHex(16), randomHex(24)
	s.pairings.add(id, pairing{secret: secret, invite: asked.Invite, expires: time.Now().Add(pairingLives)})
	claim := "/api/pro/trial/claim?pairing=" + id
	return map[string]any{
		"authorization_url": s.publicURL + "/login?next=" + url.QueryEscape(claim+"&login_only=1"),
		"checkout_url":      s.publicURL + claim + "&trial=7",
		"expires_in":        int(pairingLives.Seconds()),
		"pairing_id":        id,
		"poll_interval":     1,
		"secret":            secret,
		// The client insists on a code. Nobody has to type it, as there is no browser step.
		"user_code": "MAZE-2345",
	}, nil
}

type pairingStatus struct {
	Status       string      `json:"status"`
	Reason       string      `json:"reason,omitzero"`
	HubURL       string      `json:"hub_url,omitzero"`
	TeamBrainURL string      `json:"teambrain_url,omitzero"`
	Plan         string      `json:"plan,omitzero"`
	Team         memory.Team `json:"team,omitzero"`
	MemberID     string      `json:"user_id,omitzero"`
	SetupToken   string      `json:"setup_token,omitzero"`
}

// finishPairing needs no sign-in in a browser: the invite already names the member.
func (s *Server) finishPairing(r *http.Request) (any, error) {
	body, err := read(r, maxPairingBytes)
	if err != nil {
		return nil, err
	}
	asked, err := decode[struct {
		ID     string `json:"pairing_id"`
		Secret string `json:"secret"`
	}](body)
	if err != nil {
		return nil, err
	}
	held, ok := s.pairings.take(asked.ID, asked.Secret)
	if !ok {
		return nil, refusalError{http.StatusGone, pairingStatus{Status: "gone"}}
	}
	token := "mindmaze_" + rand.Text()
	memberID, err := s.store.Join(r.Context(), held.invite, token)
	if errors.Is(err, memory.ErrInvite) {
		return nil, refusalError{http.StatusGone, pairingStatus{Status: "join_failed", Reason: "invite_invalid"}}
	}
	if err != nil {
		return nil, err
	}
	return pairingStatus{
		Status: "ready", HubURL: s.publicURL, TeamBrainURL: s.publicURL, Plan: "teambrain_seat", Team: s.team,
		MemberID: memberID, SetupToken: token,
	}, nil
}
