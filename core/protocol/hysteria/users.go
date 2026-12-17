package hysteria

import (
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
)

func (h *Inbound) UpdateUsers(users []option.HysteriaUser) error {
	return h.UpdateUsersWithUsage(users, usageorigin.Rows{})
}

func (h *Inbound) UpdateUsersWithUsage(users []option.HysteriaUser, rows usageorigin.Rows) error {
	names := make([]string, len(users))
	for i, user := range users {
		names[i] = user.Name
	}
	slots := usageorigin.RowSlots(names)
	userList := make([]identity.Principal, 0, len(users))
	userPasswordList := make([]string, 0, len(users))
	for index, user := range users {
		principal := h.identities.Principal(user.Name)
		principal.Index = slots[index]
		userList = append(userList, principal)
		var password string
		if user.AuthString != "" {
			password = user.AuthString
		} else {
			password = string(user.Auth)
		}
		userPasswordList = append(userPasswordList, password)
	}
	h.service.UpdateUsers(userList, userPasswordList)
	h.usage.Store(rows)
	return nil
}

// CloseUserSessions cuts the sessions of users no longer enabled on this
// inbound. Updating the user list only rejects new sessions: an already
// authenticated client keeps being served until its session is cut.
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
