package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// subscriptionCipher derives a stable AES-GCM key from the panel secret. The
// secret lives in the settings table and travels with a database backup, so a
// restored installation can still decrypt the group/member tokens it copied.
// Tokens are never stored in the clear, and they are not hashes: an authorised
// administrator has to be able to copy the same link again later.
func subscriptionCipher() (cipher.AEAD, error) {
	secret, err := (&SettingService{}).GetSecret()
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256(secret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func encryptSubscriptionTokenWith(aead cipher.AEAD, token string) (string, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nonce, []byte(token), nil)
	return base64.RawURLEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func encryptSubscriptionToken(token string) (string, error) {
	aead, err := subscriptionCipher()
	if err != nil {
		return "", err
	}
	return encryptSubscriptionTokenWith(aead, token)
}

// DecryptSubscriptionToken returns the copyable token for an authorised admin.
func DecryptSubscriptionToken(encoded string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	aead, err := subscriptionCipher()
	if err != nil {
		return "", err
	}
	return decryptSubscriptionTokenRawWith(aead, raw)
}

func decryptSubscriptionTokenWith(aead cipher.AEAD, encoded string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return decryptSubscriptionTokenRawWith(aead, raw)
}

func decryptSubscriptionTokenRawWith(aead cipher.AEAD, raw []byte) (string, error) {
	if len(raw) < aead.NonceSize() {
		return "", common.NewError("subscription token is truncated")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return "", common.NewError("subscription token cannot be decrypted; was the panel secret changed?")
	}
	return string(plain), nil
}

// subscriptionCipherLoader loads the panel AEAD at most once per batch, so
// legacy token links never query the secret setting once per member.
type subscriptionCipherLoader struct {
	loaded bool
	aead   cipher.AEAD
	err    error
}

func (l *subscriptionCipherLoader) get() (cipher.AEAD, error) {
	if !l.loaded {
		l.loaded = true
		l.aead, l.err = subscriptionCipher()
	}
	return l.aead, l.err
}

// CheckSubscriptionToken compares a supplied token in constant time.
func CheckSubscriptionToken(encoded, supplied string) bool {
	if supplied == "" {
		return false
	}
	expected, err := DecryptSubscriptionToken(encoded)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(supplied)) == 1
}

func newSubscriptionID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func newSubscriptionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// newSubscriptionShortCode returns the 22-character, unpadded Base64URL
// capability used in customer-facing URLs. It is independent from the token:
// a short code is the path credential, while older links keep using
// /<subid>?token= and remain valid until the object is rotated.
func newSubscriptionShortCode() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func uniqueShortCode(db *gorm.DB, table string) (string, error) {
	for i := 0; i < 8; i++ {
		code, err := newSubscriptionShortCode()
		if err != nil {
			return "", err
		}
		var count int64
		if err := db.Table(table).Where("short_code = ?", code).Count(&count).Error; err != nil {
			return "", err
		}
		if count == 0 {
			return code, nil
		}
	}
	return "", common.NewError("unable to allocate a unique subscription short code")
}

// CreateImportSubscriptions creates the group identity and one personal
// identity per imported client in the import transaction. It is called once
// per batch; replay loads the stored IDs instead of creating new rows.
//
// Members are allocated in bounded chunks: short codes are deduplicated in
// memory and checked against existing rows with chunked IN queries (same
// 8-attempt collision policy as uniqueShortCode), then inserted with GORM's
// batch INSERT inside the caller's transaction. Any constraint/write failure
// is returned unchanged so the outer transaction rolls back the whole batch.
func CreateImportSubscriptions(tx *gorm.DB, aead cipher.AEAD, batchID, name string, clients []*model.Client) (*model.SubscriptionGroup, map[uint]*model.SubscriptionMember, error) {
	groupID, err := newSubscriptionID()
	if err != nil {
		return nil, nil, err
	}
	token, err := newSubscriptionToken()
	if err != nil {
		return nil, nil, err
	}
	enc, err := encryptSubscriptionTokenWith(aead, token)
	if err != nil {
		return nil, nil, err
	}
	shortCode, err := uniqueShortCode(tx, "subscription_groups")
	if err != nil {
		return nil, nil, err
	}
	group := &model.SubscriptionGroup{
		SubID: groupID, ShortCode: shortCode, Name: name, BatchId: batchID, TokenEnc: enc, CreatedAt: nowUnix(),
	}
	if err := tx.Create(group).Error; err != nil {
		return nil, nil, err
	}
	members := make(map[uint]*model.SubscriptionMember, len(clients))
	for start := 0; start < len(clients); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(clients) {
			end = len(clients)
		}
		chunkClients := clients[start:end]
		shortCodes, err := allocateMemberShortCodes(tx, len(chunkClients))
		if err != nil {
			return nil, nil, err
		}
		chunkMembers := make([]*model.SubscriptionMember, 0, len(chunkClients))
		for i, client := range chunkClients {
			if client == nil {
				return nil, nil, common.NewError("import subscription client is missing")
			}
			memberID, err := newSubscriptionID()
			if err != nil {
				return nil, nil, err
			}
			memberToken, err := newSubscriptionToken()
			if err != nil {
				return nil, nil, err
			}
			memberEnc, err := encryptSubscriptionTokenWith(aead, memberToken)
			if err != nil {
				return nil, nil, err
			}
			chunkMembers = append(chunkMembers, &model.SubscriptionMember{
				GroupId: group.Id, ClientId: client.Id, SubID: memberID, ShortCode: shortCodes[i], TokenEnc: memberEnc, CreatedAt: nowUnix(),
			})
		}
		if err := tx.CreateInBatches(chunkMembers, len(chunkMembers)).Error; err != nil {
			return nil, nil, err
		}
		for _, member := range chunkMembers {
			members[member.ClientId] = member
		}
	}
	return group, members, nil
}

// allocateMemberShortCodes allocates count unique capability codes for one
// bounded member chunk. Each member gets at most 8 generated candidates,
// matching uniqueShortCode's retry policy; each round performs one chunked
// existence query (never one query per member).
func allocateMemberShortCodes(tx *gorm.DB, count int) ([]string, error) {
	if count == 0 {
		return nil, nil
	}
	codes := make([]string, count)
	pending := make([]int, count)
	for i := range pending {
		pending[i] = i
	}
	assigned := make(map[string]struct{}, count)
	for attempt := 0; attempt < 8 && len(pending) > 0; attempt++ {
		candidates := make([]string, len(pending))
		unique := make([]string, 0, len(pending))
		seen := make(map[string]struct{}, len(pending))
		for i := range pending {
			code, err := newSubscriptionShortCode()
			if err != nil {
				return nil, err
			}
			candidates[i] = code
			if _, ok := seen[code]; !ok {
				seen[code] = struct{}{}
				unique = append(unique, code)
			}
		}
		var existing []string
		if len(unique) > 0 {
			if err := tx.Model(&model.SubscriptionMember{}).Where("short_code IN ?", unique).Pluck("short_code", &existing).Error; err != nil {
				return nil, err
			}
		}
		taken := make(map[string]struct{}, len(existing))
		for _, code := range existing {
			taken[code] = struct{}{}
		}
		next := make([]int, 0, len(pending))
		for i, idx := range pending {
			code := candidates[i]
			if _, collision := taken[code]; collision {
				next = append(next, idx)
				continue
			}
			if _, collision := assigned[code]; collision {
				next = append(next, idx)
				continue
			}
			assigned[code] = struct{}{}
			codes[idx] = code
		}
		pending = next
	}
	if len(pending) > 0 {
		return nil, common.NewError("unable to allocate a unique subscription short code")
	}
	return codes, nil
}

func LoadSubscriptionGroup(db *gorm.DB, id uint) (*model.SubscriptionGroup, error) {
	if db == nil {
		db = database.GetDB()
	}
	var group model.SubscriptionGroup
	err := db.Where("id = ?", id).First(&group).Error
	return &group, err
}

func LoadSubscriptionGroupBySubID(db *gorm.DB, subID string) (*model.SubscriptionGroup, error) {
	if db == nil {
		db = database.GetDB()
	}
	var group model.SubscriptionGroup
	err := db.Where("sub_id = ?", subID).First(&group).Error
	return &group, err
}

func LoadSubscriptionGroupByShortCode(db *gorm.DB, shortCode string) (*model.SubscriptionGroup, error) {
	if db == nil {
		db = database.GetDB()
	}
	var group model.SubscriptionGroup
	err := db.Where("short_code = ?", shortCode).First(&group).Error
	return &group, err
}

// LoadSubscriptionGroupForAccess accepts the new 22-character path code, or
// the legacy subscription id plus its token. An empty token is never treated
// as permission to read an arbitrary group.
func LoadSubscriptionGroupForAccess(db *gorm.DB, credential, token string) (*model.SubscriptionGroup, error) {
	if token == "" {
		return LoadSubscriptionGroupByShortCode(db, credential)
	}
	group, err := LoadSubscriptionGroupBySubID(db, credential)
	if err != nil || !CheckSubscriptionToken(group.TokenEnc, token) {
		return nil, common.NewError("subscription not found")
	}
	return group, nil
}

func LoadSubscriptionMemberByShortCode(db *gorm.DB, shortCode string) (*model.SubscriptionMember, error) {
	if db == nil {
		db = database.GetDB()
	}
	var member model.SubscriptionMember
	err := db.Where("short_code = ?", shortCode).First(&member).Error
	return &member, err
}

func LoadSubscriptionMemberForAccess(db *gorm.DB, credential, token string) (*model.SubscriptionMember, error) {
	if token == "" {
		return LoadSubscriptionMemberByShortCode(db, credential)
	}
	member, err := LoadSubscriptionMemberBySubID(db, credential)
	if err != nil || !CheckSubscriptionToken(member.TokenEnc, token) {
		return nil, common.NewError("subscription not found")
	}
	return member, nil
}

func LoadSubscriptionMemberBySubID(db *gorm.DB, subID string) (*model.SubscriptionMember, error) {
	if db == nil {
		db = database.GetDB()
	}
	var member model.SubscriptionMember
	err := db.Where("sub_id = ?", subID).First(&member).Error
	return &member, err
}

func LoadSubscriptionMemberByClientID(db *gorm.DB, clientID uint) (*model.SubscriptionMember, error) {
	if db == nil {
		db = database.GetDB()
	}
	var member model.SubscriptionMember
	err := db.Where("client_id = ?", clientID).First(&member).Error
	return &member, err
}

// SubscriptionGroupMembers returns members in import order (member id).
func SubscriptionGroupMembers(db *gorm.DB, groupID uint) ([]*model.SubscriptionMember, error) {
	if db == nil {
		db = database.GetDB()
	}
	var members []*model.SubscriptionMember
	err := db.Where("group_id = ?", groupID).Order("id").Find(&members).Error
	return members, err
}

// SubscriptionGroupClients loads the currently subscribe-able clients of a
// group, preserving member/import order and applying the same enable check as
// the legacy subscription path. Deleted or disabled clients simply drop out.
func SubscriptionGroupClients(db *gorm.DB, groupID uint) ([]*model.Client, error) {
	if db == nil {
		db = database.GetDB()
	}
	members, err := SubscriptionGroupMembers(db, groupID)
	if err != nil {
		return nil, err
	}
	ids := make([]uint, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.ClientId)
	}
	return loadSubscriptionBatchClients(db, ids, true)
}

func rotateSubscriptionToken(db *gorm.DB, table string, id uint) (string, error) {
	token, err := newSubscriptionToken()
	if err != nil {
		return "", err
	}
	enc, err := encryptSubscriptionToken(token)
	if err != nil {
		return "", err
	}
	shortCode, err := uniqueShortCode(db, table)
	if err != nil {
		return "", err
	}
	if err := db.Table(table).Where("id = ?", id).Updates(map[string]any{
		"token_enc": enc, "short_code": shortCode,
	}).Error; err != nil {
		return "", err
	}
	return token, nil
}

func RotateGroupSubscriptionToken(groupID uint) (string, error) {
	return rotateSubscriptionToken(database.GetDB(), "subscription_groups", groupID)
}

func RotateMemberSubscriptionToken(memberID uint) (string, error) {
	return rotateSubscriptionToken(database.GetDB(), "subscription_members", memberID)
}

func SetGroupSubscriptionRevoked(groupID uint, revoked bool) error {
	return database.GetDB().Model(&model.SubscriptionGroup{}).Where("id = ?", groupID).Update("revoked", revoked).Error
}

func SetMemberSubscriptionRevoked(memberID uint, revoked bool) error {
	return database.GetDB().Model(&model.SubscriptionMember{}).Where("id = ?", memberID).Update("revoked", revoked).Error
}

func RenameSubscriptionGroup(groupID uint, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return common.NewError("group name must not be empty")
	}
	return database.GetDB().Model(&model.SubscriptionGroup{}).Where("id = ?", groupID).Update("name", name).Error
}

func RemoveSubscriptionMember(memberID uint) error {
	res := database.GetDB().Where("id = ?", memberID).Delete(&model.SubscriptionMember{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return common.NewError("no such subscription member")
	}
	return nil
}

// EnsureClientSubscription gives an older client its own personal identity on
// demand. A client without a group gets a single-member group named after it.
func EnsureClientSubscription(clientID uint) (*model.SubscriptionMember, *model.SubscriptionGroup, error) {
	db := database.GetDB()
	if member, err := LoadSubscriptionMemberByClientID(db, clientID); err == nil {
		group, gerr := LoadSubscriptionGroup(db, member.GroupId)
		return member, group, gerr
	} else if !database.IsNotFound(err) {
		return nil, nil, err
	}
	var client model.Client
	if err := db.Select("id", "name").First(&client, clientID).Error; err != nil {
		return nil, nil, err
	}
	aead, aeadErr := subscriptionCipher()
	if aeadErr != nil {
		return nil, nil, aeadErr
	}
	var group *model.SubscriptionGroup
	var member *model.SubscriptionMember
	err := db.Transaction(func(tx *gorm.DB) error {
		groupID, err := newSubscriptionID()
		if err != nil {
			return err
		}
		token, err := newSubscriptionToken()
		if err != nil {
			return err
		}
		enc, err := encryptSubscriptionTokenWith(aead, token)
		if err != nil {
			return err
		}
		shortCode, err := uniqueShortCode(tx, "subscription_groups")
		if err != nil {
			return err
		}
		group = &model.SubscriptionGroup{SubID: groupID, ShortCode: shortCode, Name: client.Name, BatchId: "", TokenEnc: enc, CreatedAt: nowUnix()}
		if err := tx.Create(group).Error; err != nil {
			return err
		}
		memberID, err := newSubscriptionID()
		if err != nil {
			return err
		}
		memberToken, err := newSubscriptionToken()
		if err != nil {
			return err
		}
		memberEnc, err := encryptSubscriptionTokenWith(aead, memberToken)
		if err != nil {
			return err
		}
		memberShortCode, err := uniqueShortCode(tx, "subscription_members")
		if err != nil {
			return err
		}
		member = &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: memberID, ShortCode: memberShortCode, TokenEnc: memberEnc, CreatedAt: nowUnix()}
		return tx.Create(member).Error
	})
	return member, group, err
}

// SubscriptionLinkBase normalises the configured subscription base address.
func SubscriptionLinkBase(host string) (string, error) {
	base, err := (&SettingService{}).GetFinalSubURI(host)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/", nil
}

func GroupSubscriptionLink(base string, group *model.SubscriptionGroup) (string, error) {
	return groupSubscriptionLinkWithAEADLoader(base, group, subscriptionCipher)
}

func groupSubscriptionLinkWithAEADLoader(base string, group *model.SubscriptionGroup, loadAEAD func() (cipher.AEAD, error)) (string, error) {
	if group == nil || group.Revoked {
		return "", nil
	}
	if group.ShortCode != "" {
		return base + "g/" + group.ShortCode, nil
	}
	aead, err := loadAEAD()
	if err != nil {
		return "", err
	}
	token, err := decryptSubscriptionTokenWith(aead, group.TokenEnc)
	if err != nil {
		return "", err
	}
	return base + "g/" + group.SubID + "?token=" + token, nil
}

// GroupViewLink is the browser page for a whole group. It shares the group
// token with the subscription link, so holding either grants the same scope.
func GroupViewLink(base string, group *model.SubscriptionGroup) (string, error) {
	if group == nil || group.Revoked {
		return "", nil
	}
	if group.ShortCode != "" {
		return base + "view/g/" + group.ShortCode, nil
	}
	token, err := DecryptSubscriptionToken(group.TokenEnc)
	if err != nil {
		return "", err
	}
	return base + "view/g/" + group.SubID + "?token=" + token, nil
}

// MemberViewLink is the browser page for one client. It only carries that
// member's token and therefore cannot reveal the rest of the group.
func MemberViewLink(base string, member *model.SubscriptionMember) (string, error) {
	if member == nil || member.Revoked {
		return "", nil
	}
	if member.ShortCode != "" {
		return base + "view/c/" + member.ShortCode, nil
	}
	token, err := DecryptSubscriptionToken(member.TokenEnc)
	if err != nil {
		return "", err
	}
	return base + "view/c/" + member.SubID + "?token=" + token, nil
}

func MemberSubscriptionLink(base string, member *model.SubscriptionMember) (string, error) {
	return memberSubscriptionLinkWithAEADLoader(base, member, subscriptionCipher)
}

func memberSubscriptionLinkWithAEADLoader(base string, member *model.SubscriptionMember, loadAEAD func() (cipher.AEAD, error)) (string, error) {
	if member == nil || member.Revoked {
		return "", nil
	}
	if member.ShortCode != "" {
		return base + "c/" + member.ShortCode, nil
	}
	aead, err := loadAEAD()
	if err != nil {
		return "", err
	}
	token, err := decryptSubscriptionTokenWith(aead, member.TokenEnc)
	if err != nil {
		return "", err
	}
	return base + "c/" + member.SubID + "?token=" + token, nil
}

// EnsureSubscriptionShortCodes backfills rows created before capability URLs
// existed. It is idempotent and only allocates a code for an empty column.
func EnsureSubscriptionShortCodes() error {
	db := database.GetDB()
	if db == nil {
		return nil
	}
	for _, table := range []string{"subscription_groups", "subscription_members"} {
		var ids []uint
		if err := db.Table(table).Where("short_code IS NULL OR short_code = ''").Pluck("id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			code, err := uniqueShortCode(db, table)
			if err != nil {
				return err
			}
			if err := db.Table(table).Where("id = ? AND (short_code IS NULL OR short_code = '')", id).
				Update("short_code", code).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func SetSubscriptionGroupCustomerName(groupID uint, name string) error {
	name = strings.TrimSpace(name)
	if len([]rune(name)) > 80 {
		return common.NewError("customer name is too long")
	}
	return database.GetDB().Model(&model.SubscriptionGroup{}).Where("id = ?", groupID).Update("customer_name", name).Error
}

func SetSubscriptionMemberCustomerName(memberID uint, name string) error {
	name = strings.TrimSpace(name)
	if len([]rune(name)) > 80 {
		return common.NewError("customer name is too long")
	}
	return database.GetDB().Model(&model.SubscriptionMember{}).Where("id = ?", memberID).Update("customer_name", name).Error
}

// EnrichImportResult adds subscription IDs and (when includeLinks is set) the
// copyable links to an import result. Stored plaintext links are never trusted:
// every link/revoked/name projection is cleared first, the group must match the
// current stable SubscriptionID AND batchId, and each member must match the
// same group, ClientID and SubscriptionID. Only the current batch's item ids
// are queried, in bounded chunks, preserving result order. includeLinks=false
// never reads short_code/token_enc columns or the secret/key settings.
func (s *ImportService) EnrichImportResult(db *gorm.DB, res *ImportResult, hostname string, includeLinks bool) {
	if res == nil {
		return
	}
	res.GroupSubscription.Name = ""
	res.GroupSubscription.Link = ""
	res.GroupSubscription.Revoked = false
	for i := range res.Items {
		res.Items[i].SubscriptionLink = ""
		res.Items[i].SubscriptionRevoked = false
	}
	if db == nil {
		db = database.GetDB()
	}
	groupSubID := res.GroupSubscription.SubscriptionID
	if db == nil || groupSubID == "" || res.BatchID == "" {
		return
	}
	groupFields := []string{"id", "sub_id", "batch_id", "name", "revoked"}
	if includeLinks {
		groupFields = append(groupFields, "short_code", "token_enc")
	}
	var group model.SubscriptionGroup
	err := db.Model(&model.SubscriptionGroup{}).Select(strings.Join(groupFields, ", ")).
		Where("sub_id = ? AND batch_id = ?", groupSubID, res.BatchID).First(&group).Error
	if err != nil {
		if !database.IsNotFound(err) {
			logger.Warning("unable to load subscription group: ", err)
		}
		return
	}
	res.GroupSubscription.Name = group.Name
	res.GroupSubscription.Revoked = group.Revoked

	base := ""
	var loader subscriptionCipherLoader
	if includeLinks {
		computedBase, err := SubscriptionLinkBase(hostname)
		if err != nil {
			logger.Warning("unable to build subscription base: ", err)
		} else {
			base = computedBase
			if link, err := groupSubscriptionLinkWithAEADLoader(base, &group, loader.get); err == nil {
				res.GroupSubscription.Link = link
			}
		}
	}

	memberFields := []string{"id", "group_id", "client_id", "sub_id", "revoked"}
	if includeLinks {
		memberFields = append(memberFields, "short_code", "token_enc")
	}
	for start := 0; start < len(res.Items); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(res.Items) {
			end = len(res.Items)
		}
		itemIDs := make([]string, 0, end-start)
		seen := make(map[string]struct{}, end-start)
		for i := start; i < end; i++ {
			if res.Items[i].ClientID == 0 || res.Items[i].SubscriptionID == "" {
				continue
			}
			subID := res.Items[i].SubscriptionID
			if _, ok := seen[subID]; ok {
				continue
			}
			seen[subID] = struct{}{}
			itemIDs = append(itemIDs, subID)
		}
		if len(itemIDs) == 0 {
			continue
		}
		var members []model.SubscriptionMember
		if err := db.Model(&model.SubscriptionMember{}).Select(strings.Join(memberFields, ", ")).
			Where("group_id = ? AND sub_id IN ?", group.Id, itemIDs).Find(&members).Error; err != nil {
			logger.Warning("unable to load subscription members: ", err)
			continue
		}
		bySubID := make(map[string]*model.SubscriptionMember, len(members))
		for i := range members {
			bySubID[members[i].SubID] = &members[i]
		}
		for i := start; i < end; i++ {
			item := &res.Items[i]
			if item.ClientID == 0 || item.SubscriptionID == "" {
				continue
			}
			member := bySubID[item.SubscriptionID]
			if member == nil || member.GroupId != group.Id || member.ClientId != item.ClientID {
				continue
			}
			item.SubscriptionRevoked = member.Revoked
			if includeLinks && base != "" {
				if link, err := memberSubscriptionLinkWithAEADLoader(base, member, loader.get); err == nil {
					item.SubscriptionLink = link
				}
			}
		}
	}
}

// DeleteClientSubscriptions removes the personal subscription row of every
// deleted client. A group that no longer has any members is removed too; a
// group shared with surviving clients keeps its identity and token.
func DeleteClientSubscriptions(tx *gorm.DB, clientIDs []uint) error {
	if len(clientIDs) == 0 {
		return nil
	}
	const chunk = 400
	groupIDs := make(map[uint]bool)
	for start := 0; start < len(clientIDs); start += chunk {
		end := start + chunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var members []model.SubscriptionMember
		if err := tx.Where("client_id in ?", clientIDs[start:end]).Find(&members).Error; err != nil {
			return err
		}
		for _, member := range members {
			if member.GroupId != 0 {
				groupIDs[member.GroupId] = true
			}
		}
		if err := tx.Where("client_id in ?", clientIDs[start:end]).
			Delete(&model.SubscriptionMember{}).Error; err != nil {
			return err
		}
	}
	ids := make([]uint, 0, len(groupIDs))
	for id := range groupIDs {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		var removed []uint
		if err := tx.Model(model.SubscriptionGroup{}).
			Where("id IN ?", ids[start:end]).
			Where("NOT EXISTS (SELECT 1 FROM subscription_members WHERE subscription_members.group_id = subscription_groups.id)").
			Pluck("id", &removed).Error; err != nil {
			return err
		}
		if err := CleanupRelayBindingsForGroups(tx, removed); err != nil {
			return err
		}
		if err := tx.Where("id IN ?", removed).Delete(&model.SubscriptionGroup{}).Error; err != nil {
			return err
		}
	}
	return nil
}
