package vmess

import (
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *Inbound) UpdateUsers(users []option.VMessUser) error {
	return h.UpdateUsersWithUsage(users, usageorigin.Rows{})
}

func (h *Inbound) UpdateUsersWithUsage(users []option.VMessUser, rows usageorigin.Rows) error {
	slots := usageorigin.RowSlots(common.Map(users, func(it option.VMessUser) string { return it.Name }))
	err := h.service.UpdateUsers(common.MapIndexed(users, func(index int, it option.VMessUser) identity.Principal {
		principal := h.identities.Principal(it.Name)
		principal.Index = slots[index]
		return principal
	}), common.Map(users, func(it option.VMessUser) string {
		return it.UUID
	}), common.Map(users, func(it option.VMessUser) int {
		return it.AlterId
	}))
	if err != nil {
		h.usage.Store(usageorigin.Rows{})
		return err
	}
	h.usage.Store(rows)
	return nil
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

var _ usersession.ClientCloser = (*Inbound)(nil)
var _ usersession.Closer = (*Inbound)(nil)
