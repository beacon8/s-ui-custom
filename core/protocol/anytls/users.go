package anytls

import (
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *Inbound) UpdateUsers(users []option.AnyTLSUser) error {
	return h.UpdateUsersWithUsage(users, usageorigin.Rows{})
}

func (h *Inbound) UpdateUsersWithUsage(users []option.AnyTLSUser, rows usageorigin.Rows) error {
	h.service.UpdateUsers(h.serviceUsers(users, rows))
	h.usage.Store(rows)
	return nil
}

// serviceUsers resolves each row's stable principal from the same identity
// snapshot and row table that build the auth table. Duplicate names, unknown
// rows and stale principals stay unverified so they never claim a customer id.
func (h *Inbound) serviceUsers(users []option.AnyTLSUser, rows usageorigin.Rows) []serviceUser {
	names := common.Map(users, func(it option.AnyTLSUser) string { return it.Name })
	slots := usageorigin.RowSlots(names)
	snapshot := h.identities.Acquire()
	out := make([]serviceUser, len(users))
	for index, user := range users {
		entry := serviceUser{Name: user.Name, Password: user.Password, Slot: slots[index]}
		if slot := slots[index]; slot != 0 && user.Name != "" {
			state, id := rows.At(index)
			principal := snapshot.Principal(user.Name)
			principal.Index = slot
			switch state {
			case usageorigin.Panel:
				if id != 0 && principal.ClientID == id {
					entry.Principal = principal
					entry.Verified = true
				}
			case usageorigin.Static:
				entry.Principal = principal
				entry.Verified = true
			}
		}
		out[index] = entry
	}
	return out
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

var _ usersession.Closer = (*Inbound)(nil)
