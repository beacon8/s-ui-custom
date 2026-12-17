package tuic

import (
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"

	"github.com/gofrs/uuid/v5"
)

func (h *Inbound) buildUsers(users []option.TUICUser) ([]identity.Principal, [][16]byte, []string, error) {
	names := make([]string, len(users))
	for i, user := range users {
		names[i] = user.Name
	}
	slots := usageorigin.RowSlots(names)
	userList := make([]identity.Principal, 0, len(users))
	userUUIDList := make([][16]byte, 0, len(users))
	userPasswordList := make([]string, 0, len(users))
	for index, user := range users {
		if user.UUID == "" {
			return nil, nil, nil, E.New("missing uuid for user ", index)
		}
		userUUID, err := uuid.FromString(user.UUID)
		if err != nil {
			return nil, nil, nil, E.Cause(err, "invalid uuid for user ", index)
		}
		principal := h.identities.Principal(user.Name)
		principal.Index = slots[index]
		userList = append(userList, principal)
		userUUIDList = append(userUUIDList, userUUID)
		userPasswordList = append(userPasswordList, user.Password)
	}
	return userList, userUUIDList, userPasswordList, nil
}

func (h *Inbound) UpdateUsers(users []option.TUICUser) error {
	return h.UpdateUsersWithUsage(users, usageorigin.Rows{})
}

func (h *Inbound) UpdateUsersWithUsage(users []option.TUICUser, rows usageorigin.Rows) error {
	userList, userUUIDList, userPasswordList, err := h.buildUsers(users)
	if err != nil {
		h.usage.Store(usageorigin.Rows{})
		return err
	}
	h.server.UpdateUsers(userList, userUUIDList, userPasswordList)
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
