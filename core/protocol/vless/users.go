package vless

import (
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
)

func (h *Inbound) UpdateUsers(users []option.VLESSUser) error {
	return h.service.UpdateUsers(users)
}

func (h *Inbound) UpdateUsersWithOrigins(users []option.VLESSUser, panel []PanelUsageOrigin) error {
	return h.service.updateUsersWithOrigins(users, usageOrigins{panel: panel}, nil)
}

// CloseUserSessions cuts the multiplex sessions of users no longer enabled on
// this inbound. Updating the user list only rejects new sessions: the streams
// of an already authenticated multiplex session are never re-checked.
func (h *Inbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.sessions.CloseUsers(keep)
}

// KickUserSessions cuts the sessions of one user on demand, without locking the
// user out: they may connect again immediately.
func (h *Inbound) KickUserSessions(user string) int {
	return h.sessions.KickUserSessions(user)
}

// CloseClientSessions permanently revokes protocol carriers by captured stable
// ClientID (permanent blockTimeout fallback when a carrier cannot be located).
func (h *Inbound) CloseClientSessions(clientIDs []uint64) int {
	return h.sessions.CloseClients(clientIDs)
}

// KickClientSessions actively disconnects one still-authorized stable ClientID
// (temporary kickMuteWindow fallback), preserving active-kick semantics.
func (h *Inbound) KickClientSessions(clientID uint64) int {
	return h.sessions.KickClient(clientID)
}

// RetireInvalidAuth retires the generations of credentials removed or changed
// by the latest successful auth-table switch. It returns only newly retired
// tokens; callers close routed sessions and carriers registered with them.
func (h *Inbound) RetireInvalidAuth() []*identity.AuthGeneration {
	return h.service.retireInvalidGenerations()
}

// CloseRetiredAuthCarriers closes protocol carriers registered with exactly
// the listed retired generations, leaving current-generation carriers on this
// inbound (including the same ClientID's new credential) untouched.
func (h *Inbound) CloseRetiredAuthCarriers(generations []*identity.AuthGeneration) int {
	return h.sessions.CloseAuthGenerations(generations)
}

var _ usersession.ClientCloser = (*Inbound)(nil)
var _ usersession.Closer = (*Inbound)(nil)
var _ usersession.AuthGenerationRevoker = (*Inbound)(nil)
