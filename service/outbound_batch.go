package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	outboundBatchMaxItems  = maxImportNodes
	outboundBatchMaxIssues = 50
)

// OutboundBatchRequest is the JSON body of the authenticated outbound batch
// create endpoint. DryRun performs the same validation/collection checks
// without writing anything.
type OutboundBatchRequest struct {
	Outbounds []json.RawMessage `json:"outbounds"`
	DryRun    bool              `json:"dryRun,omitempty"`
}

// OutboundBatchIssue is a bounded, safe preflight/validation reason. It
// deliberately carries only an optional index and a fixed safe reason; tags,
// options and credentials are never echoed.
type OutboundBatchIssue struct {
	Index   *int   `json:"index,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type OutboundBatchResult struct {
	BatchID         string               `json:"batchId,omitempty"`
	Saved           bool                 `json:"saved"`
	Count           int                  `json:"count"`
	Status          string               `json:"status,omitempty"`
	Applied         bool                 `json:"applied"`
	Core            ImportCoreStatus     `json:"core"`
	Replayed        bool                 `json:"replayed,omitempty"`
	DryRun          bool                 `json:"dryRun,omitempty"`
	Valid           bool                 `json:"valid,omitempty"`
	Issues          []OutboundBatchIssue `json:"issues,omitempty"`
	IssueCount      int                  `json:"issueCount,omitempty"`
	IssuesTruncated bool                 `json:"issuesTruncated,omitempty"`
}

type OutboundBatchError struct {
	Code            string               `json:"code"`
	Message         string               `json:"message"`
	Saved           bool                 `json:"saved,omitempty"`
	BatchID         string               `json:"batchId,omitempty"`
	Issues          []OutboundBatchIssue `json:"issues,omitempty"`
	IssueCount      int                  `json:"issueCount,omitempty"`
	IssuesTruncated bool                 `json:"issuesTruncated,omitempty"`
	Core            *ImportCoreStatus    `json:"core,omitempty"`
}

func (e *OutboundBatchError) Error() string { return e.Message }

type outboundBatchIssues struct {
	items []OutboundBatchIssue
	total int
}

func (c *outboundBatchIssues) add(index *int, code, message string) {
	c.total++
	if len(c.items) >= outboundBatchMaxIssues {
		return
	}
	issue := OutboundBatchIssue{Code: code, Message: message}
	if index != nil {
		i := *index
		issue.Index = &i
	}
	c.items = append(c.items, issue)
}

func (c *outboundBatchIssues) index(index int, code, message string) {
	c.add(&index, code, message)
}

func (c *outboundBatchIssues) bounded() ([]OutboundBatchIssue, int, bool) {
	if len(c.items) == 0 {
		return nil, c.total, false
	}
	out := append([]OutboundBatchIssue(nil), c.items...)
	return out, c.total, c.total > len(out)
}

func (c *outboundBatchIssues) applyToResult(res *OutboundBatchResult) {
	res.Issues, res.IssueCount, res.IssuesTruncated = c.bounded()
	res.Valid = c.total == 0
}

const implicitDefaultGuardMessage = "route.final is unset and the first outbound is exclusively bound; set route.final before adding outbounds"

func (c *outboundBatchIssues) addImplicitDefaultGuard(err error) {
	if err == nil {
		return
	}
	if strings.Contains(err.Error(), "route.final is unset") {
		c.add(nil, "IMPLICIT_DEFAULT_CONFLICT", implicitDefaultGuardMessage)
		return
	}
	c.add(nil, "DB_ERROR", "unable to verify the implicit default outbound")
}

func (c *outboundBatchIssues) error() *OutboundBatchError {
	issues, count, truncated := c.bounded()
	return &OutboundBatchError{
		Code:            "VALIDATION_FAILED",
		Message:         "the batch was not created; every listed issue must be fixed first",
		Issues:          issues,
		IssueCount:      count,
		IssuesTruncated: truncated,
	}
}

type outboundBatchPreparedItem struct {
	index          int
	row            *model.Outbound
	tag            string
	typeName       string
	refs           []string
	defaultRef     string
	isGroup        bool
	groupRefs      []string
	groupMalformed bool
	valid          bool
}

type outboundBatchPrepared struct {
	items []*outboundBatchPreparedItem
	rows  []*model.Outbound
}

func outboundBatchCanonicalItems(items []json.RawMessage) []any {
	out := make([]any, 0, len(items))
	for _, raw := range items {
		trimmed := bytes.TrimSpace(raw)
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var value any
		if err := dec.Decode(&value); err != nil {
			out = append(out, string(trimmed))
			continue
		}
		out = append(out, value)
	}
	return out
}

func outboundBatchHash(req *OutboundBatchRequest) string {
	payload := struct {
		Kind      string `json:"kind"`
		Outbounds []any  `json:"outbounds"`
	}{Kind: "outbound_batch_v1", Outbounds: outboundBatchCanonicalItems(req.Outbounds)}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func outboundBatchStoredRequest(count int) json.RawMessage {
	// No options, tags or credentials are stored in the idempotency/audit row.
	raw, _ := json.Marshal(struct {
		Kind  string `json:"kind"`
		Count int    `json:"count"`
	}{Kind: "outbound_batch", Count: count})
	return raw
}

func outboundBatchCheckEnvelope(req *OutboundBatchRequest) *OutboundBatchError {
	if req == nil {
		return &OutboundBatchError{Code: "BAD_REQUEST", Message: "request body is required"}
	}
	if len(req.Outbounds) == 0 {
		issues := &outboundBatchIssues{}
		issues.add(nil, "EMPTY_BATCH", "outbounds must contain at least one outbound")
		return issues.error()
	}
	if len(req.Outbounds) > outboundBatchMaxItems {
		message := fmt.Sprintf("a batch may contain at most %d outbounds", outboundBatchMaxItems)
		issues := &outboundBatchIssues{}
		issues.add(nil, "BATCH_TOO_LARGE", message)
		err := issues.error()
		err.Code = "BATCH_TOO_LARGE"
		err.Message = message
		return err
	}
	return nil
}

func outboundBatchValidateOutbound(row *model.Outbound) bool {
	if row.Type == "" || row.Tag == "" {
		return false
	}
	encoded, err := row.MarshalJSON()
	if err != nil {
		return false
	}
	return validationCore().ValidateOutbound(encoded) == nil
}

func parseOutboundBatchEntry(raw json.RawMessage, index int, issues *outboundBatchIssues) *outboundBatchPreparedItem {
	item := &outboundBatchPreparedItem{index: index}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		issues.index(index, "INVALID_OUTBOUND", "outbound must be a JSON object")
		return item
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		issues.index(index, "INVALID_OUTBOUND", "outbound must be a JSON object")
		return item
	}
	before := issues.total
	if rawID, ok := fields["id"]; ok && !bytes.Equal(bytes.TrimSpace(rawID), []byte("null")) {
		var value interface{}
		dec := json.NewDecoder(bytes.NewReader(rawID))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			issues.index(index, "INVALID_OUTBOUND_ID", "outbound id must be zero or omitted")
		} else if number, ok := value.(json.Number); ok {
			id, err := number.Int64()
			if err != nil || id != 0 {
				issues.index(index, "INVALID_OUTBOUND_ID", "new outbounds must not carry a non-zero id")
			}
		} else if value != nil {
			issues.index(index, "INVALID_OUTBOUND_ID", "outbound id must be zero or omitted")
		}
	}
	var typeName, tag string
	if rawType, ok := fields["type"]; ok {
		if err := json.Unmarshal(rawType, &typeName); err != nil {
			issues.index(index, "OUTBOUND_TYPE_REQUIRED", "outbound type must be a string")
		}
	}
	if rawTag, ok := fields["tag"]; ok {
		if err := json.Unmarshal(rawTag, &tag); err != nil {
			issues.index(index, "OUTBOUND_TAG_REQUIRED", "outbound tag must be a string")
		}
	}
	typeName = strings.TrimSpace(typeName)
	tag = strings.TrimSpace(tag)
	item.tag = tag
	item.typeName = typeName
	if typeName == "" {
		issues.index(index, "OUTBOUND_TYPE_REQUIRED", "outbound type is required")
	}
	if tag == "" {
		issues.index(index, "OUTBOUND_TAG_REQUIRED", "outbound tag is required")
	}
	exactOptions, err := outboundRequestExactOptionsJSON(trimmed)
	if err != nil {
		issues.index(index, "INVALID_OUTBOUND", "outbound options must be valid JSON")
		return item
	}
	row := &model.Outbound{Type: typeName, Tag: tag, Options: exactOptions}
	if typeName != "" && tag != "" && !outboundBatchValidateOutbound(row) {
		issues.index(index, "INVALID_OUTBOUND", "outbound options are invalid")
	}
	// Parse group references and detour references from the exact stored
	// options; validation/replay must never rewrite tags or options.
	var options map[string]json.RawMessage
	if err := json.Unmarshal(exactOptions, &options); err == nil {
		kind := strings.ToLower(typeName)
		if kind == "selector" || kind == "urltest" {
			item.isGroup = true
			if rawRefs, ok := options["outbounds"]; ok && !bytes.Equal(bytes.TrimSpace(rawRefs), []byte("null")) {
				var refs []string
				if err := json.Unmarshal(rawRefs, &refs); err != nil {
					item.groupMalformed = true
					issues.index(index, "INVALID_OUTBOUND", "outbound group references must be a string list")
				} else {
					item.groupRefs = refs
					for _, ref := range refs {
						if strings.TrimSpace(ref) == "" {
							issues.index(index, "OUTBOUND_REFERENCE_INVALID", "outbound group reference must not be empty")
							continue
						}
						item.refs = append(item.refs, ref)
					}
				}
			}
			// sing-box rejects a selector/urltest with no members when the
			// outbound is created, so the preflight must catch it before write.
			if !item.groupMalformed && len(item.groupRefs) == 0 {
				issues.index(index, "OUTBOUND_GROUP_EMPTY", "outbound group must reference at least one outbound")
			}
			if rawDefault, ok := options["default"]; ok && !bytes.Equal(bytes.TrimSpace(rawDefault), []byte("null")) {
				var def string
				if err := json.Unmarshal(rawDefault, &def); err != nil {
					issues.index(index, "INVALID_OUTBOUND", "outbound group default must be a string")
				} else if def != "" {
					item.defaultRef = def
					item.refs = append(item.refs, def)
				}
			}
		}
		if rawDetour, ok := options["detour"]; ok && !bytes.Equal(bytes.TrimSpace(rawDetour), []byte("null")) {
			var detour string
			if err := json.Unmarshal(rawDetour, &detour); err != nil {
				issues.index(index, "INVALID_OUTBOUND", "outbound detour must be a string")
			} else if detour != "" {
				item.refs = append(item.refs, detour)
			}
		}
	}
	item.row = row
	item.valid = issues.total == before
	return item
}

// outboundBatchCycleTags reports every batch tag that lies on a reference
// cycle inside the batch (selector/urltest members or detour chains). Only
// batch-internal edges are followed, so references into existing rows and
// legal forward references stay untouched and no table scan is added.
func outboundBatchCycleTags(items []*outboundBatchPreparedItem, batchTagSet map[string]bool) map[string]bool {
	var order []string
	adj := make(map[string][]string, len(items))
	for _, item := range items {
		if item == nil || item.tag == "" {
			continue
		}
		if _, exists := adj[item.tag]; exists {
			continue
		}
		order = append(order, item.tag)
		edges := make([]string, 0, len(item.refs))
		for _, ref := range item.refs {
			if ref == item.tag || !batchTagSet[ref] {
				continue
			}
			edges = append(edges, ref)
		}
		adj[item.tag] = edges
	}
	state := make(map[string]int, len(order))
	inCycle := make(map[string]bool)
	var stack []string
	var visit func(string)
	visit = func(tag string) {
		state[tag] = 1
		stack = append(stack, tag)
		for _, next := range adj[tag] {
			switch state[next] {
			case 0:
				visit(next)
			case 1:
				for i := len(stack) - 1; i >= 0; i-- {
					inCycle[stack[i]] = true
					if stack[i] == next {
						break
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[tag] = 2
	}
	for _, tag := range order {
		if state[tag] == 0 {
			visit(tag)
		}
	}
	return inCycle
}

func outboundBatchTags(items []*outboundBatchPreparedItem) []string {
	seen := make(map[string]bool, len(items))
	tags := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || item.tag == "" || seen[item.tag] {
			continue
		}
		seen[item.tag] = true
		tags = append(tags, item.tag)
	}
	return tags
}

func prepareOutboundBatch(db *gorm.DB, req *OutboundBatchRequest, issues *outboundBatchIssues) *outboundBatchPrepared {
	prepared := &outboundBatchPrepared{
		items: make([]*outboundBatchPreparedItem, 0, len(req.Outbounds)),
		rows:  make([]*model.Outbound, 0, len(req.Outbounds)),
	}
	for i, raw := range req.Outbounds {
		item := parseOutboundBatchEntry(raw, i, issues)
		prepared.items = append(prepared.items, item)
		if item.valid && item.row != nil {
			prepared.rows = append(prepared.rows, item.row)
		}
	}
	// Batch-internal duplicates across the whole batch, including after 100.
	seen := make(map[string]int, len(prepared.items))
	for _, item := range prepared.items {
		if item == nil || item.tag == "" {
			continue
		}
		if first, exists := seen[item.tag]; exists {
			_ = first
			issues.index(item.index, "OUTBOUND_TAG_DUPLICATE", "outbound tag conflicts with another item in this batch")
		} else {
			seen[item.tag] = item.index
		}
	}
	// Collection SQL in chunks: existing outbound tags and endpoint tags.
	tags := outboundBatchTags(prepared.items)
	if len(tags) > 0 {
		existingOutbounds, err := existingValues(db, "outbounds", "tag", tags)
		if err != nil {
			issues.add(nil, "DB_ERROR", "unable to check existing outbound tags")
		}
		existingEndpoints, err := existingValues(db, "endpoints", "tag", tags)
		if err != nil {
			issues.add(nil, "DB_ERROR", "unable to check existing endpoint tags")
		}
		for _, item := range prepared.items {
			if item == nil || item.tag == "" {
				continue
			}
			if existingOutbounds[item.tag] {
				issues.index(item.index, "OUTBOUND_TAG_CONFLICT", "outbound tag is already in use")
			}
			if existingEndpoints[item.tag] {
				issues.index(item.index, "ENDPOINT_TAG_CONFLICT", "endpoint tag is already in use")
			}
		}
	}
	// Group/detour references must resolve to the batch itself or existing
	// outbounds/endpoints. References inside the batch are preserved exactly.
	batchTagSet := make(map[string]bool, len(tags))
	for _, tag := range tags {
		batchTagSet[tag] = true
	}
	missingRefSet := make(map[string]bool)
	for _, item := range prepared.items {
		if item == nil {
			continue
		}
		if item.defaultRef != "" {
			found := false
			rawRefs := item.refs
			// The default was appended to refs; ensure it is in its group list
			// by checking the options' outbounds list length vs refs (last item).
			if len(rawRefs) > 0 && rawRefs[len(rawRefs)-1] == item.defaultRef {
				inGroup := false
				for _, ref := range rawRefs[:len(rawRefs)-1] {
					if ref == item.defaultRef {
						inGroup = true
						break
					}
				}
				found = inGroup
			}
			if !found {
				issues.index(item.index, "URLTEST_DEFAULT_NOT_IN_GROUP", "outbound group default must be one of its outbounds")
			}
		}
		for _, ref := range item.refs {
			if ref == item.tag {
				issues.index(item.index, "OUTBOUND_REFERENCE_INVALID", "outbound group cannot reference itself")
				continue
			}
			if !batchTagSet[ref] {
				missingRefSet[ref] = true
			}
		}
	}
	inCycle := outboundBatchCycleTags(prepared.items, batchTagSet)
	if len(inCycle) > 0 {
		for _, item := range prepared.items {
			if item == nil || item.tag == "" || !inCycle[item.tag] {
				continue
			}
			issues.index(item.index, "OUTBOUND_REFERENCE_CYCLE", "outbound references form a cycle")
			item.valid = false
		}
	}
	if len(missingRefSet) > 0 {
		refs := make([]string, 0, len(missingRefSet))
		for ref := range missingRefSet {
			refs = append(refs, ref)
		}
		existingRefOutbounds, err := existingValues(db, "outbounds", "tag", refs)
		if err != nil {
			issues.add(nil, "DB_ERROR", "unable to validate outbound references")
		}
		existingRefEndpoints, err := existingValues(db, "endpoints", "tag", refs)
		if err != nil {
			issues.add(nil, "DB_ERROR", "unable to validate endpoint references")
		}
		for _, item := range prepared.items {
			if item == nil {
				continue
			}
			reported := make(map[string]bool)
			for _, ref := range item.refs {
				if ref == item.tag || batchTagSet[ref] || existingRefOutbounds[ref] || existingRefEndpoints[ref] {
					continue
				}
				if reported[ref] {
					continue
				}
				reported[ref] = true
				issues.index(item.index, "OUTBOUND_REFERENCE_MISSING", "referenced outbound or endpoint does not exist")
			}
		}
	}
	prepared.rows = prepared.rows[:0]
	for _, item := range prepared.items {
		if item != nil && item.valid && item.row != nil {
			prepared.rows = append(prepared.rows, item.row)
		}
	}
	return prepared
}

func outboundBatchResultFromStored(batch *model.ImportBatch, stored *ImportResult, replayed bool) (*OutboundBatchResult, *OutboundBatchError) {
	if batch == nil || stored == nil {
		return nil, &OutboundBatchError{Code: "INTERNAL", Message: "unable to read saved outbound batch"}
	}
	core := stored.Core
	core.ApplyVersion = stored.Core.ApplyVersion
	res := &OutboundBatchResult{
		BatchID:  batch.BatchId,
		Saved:    true,
		Count:    batch.Count,
		Applied:  batch.Status == "applied" && core.Status == "applied",
		Core:     core,
		Replayed: replayed,
	}
	if res.Applied {
		res.Status = "applied"
		return res, nil
	}
	if batch.Status == "apply_failed" || core.Status == "failed" {
		return nil, &OutboundBatchError{
			Code:    "CORE_APPLY_FAILED",
			Message: "the batch was saved but the core rejected it; inspect the core state before retrying",
			Saved:   true,
			BatchID: batch.BatchId,
			Core:    &core,
		}
	}
	res.Status = "saved_pending_apply"
	return res, nil
}

func outboundBatchDecodeReplay(existing *model.ImportBatch, hash string) (*OutboundBatchResult, *OutboundBatchError) {
	if existing == nil {
		return nil, &OutboundBatchError{Code: "INTERNAL", Message: "unable to read idempotent batch"}
	}
	if existing.RequestHash != hash {
		return nil, &OutboundBatchError{
			Code:    "IDEMPOTENCY_CONFLICT",
			Message: "this Idempotency-Key was already used with a different request body",
			BatchID: existing.BatchId,
		}
	}
	var stored ImportResult
	if err := json.Unmarshal([]byte(existing.Result), &stored); err != nil {
		return nil, &OutboundBatchError{Code: "BATCH_CORRUPT", Message: "the stored result of this idempotency key cannot be read", BatchID: existing.BatchId}
	}
	if ierr := validateImportStoredResultIdentity(existing, &stored); ierr != nil {
		return nil, &OutboundBatchError{Code: "BATCH_CORRUPT", Message: ierr.Message, BatchID: existing.BatchId}
	}
	if _, err := parseImportBatchOutboundEvidence(existing, len(stored.Items)); err != nil {
		return nil, &OutboundBatchError{Code: "BATCH_CORRUPT", Message: "the stored outbound batch evidence is invalid", BatchID: existing.BatchId}
	}
	return outboundBatchResultFromStored(existing, &stored, true)
}

func outboundBatchLoadReplayTx(tx *gorm.DB, actor, idemKey, hash string) (*OutboundBatchResult, *OutboundBatchError, bool) {
	if idemKey == "" {
		return nil, nil, false
	}
	var existing model.ImportBatch
	if err := tx.Where("actor = ? AND idem_key = ?", actor, idemKey).Limit(1).Find(&existing).Error; err != nil {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to check the batch idempotency key"}, true
	}
	if existing.Id == 0 {
		return nil, nil, false
	}
	res, err := outboundBatchDecodeReplay(&existing, hash)
	return res, err, true
}

func outboundBatchResolveConcurrent(db *gorm.DB, actor, idemKey, hash string) (*OutboundBatchResult, *OutboundBatchError, bool) {
	if db == nil || idemKey == "" {
		return nil, nil, false
	}
	var existing model.ImportBatch
	if err := db.Where("actor = ? AND idem_key = ?", actor, idemKey).Limit(1).Find(&existing).Error; err != nil || existing.Id == 0 {
		return nil, nil, false
	}
	res, err := outboundBatchDecodeReplay(&existing, hash)
	return res, err, true
}

func outboundBatchWriteErrorMessage(err error) string {
	if err == nil {
		return "the batch could not be saved"
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "unique") || strings.Contains(text, "duplicate") || strings.Contains(text, "already in use") {
		return "outbound tag is already in use"
	}
	return "the batch could not be saved"
}

func outboundBatchCoreStatusError(core ImportCoreStatus, batchID string, saved bool, code string) *OutboundBatchError {
	if code == "" || code == "CORE_APPLY_FAILED" {
		code = "CORE_APPLY_FAILED"
	}
	message := "the batch was saved but the core rejected it; inspect the core state before retrying"
	if code == "BATCH_STATUS_UNSAVED" {
		message = "the batch was saved but its core status could not be recorded; inspect before retrying"
	}
	return &OutboundBatchError{
		Code:    code,
		Message: message,
		Saved:   saved,
		BatchID: batchID,
		Core:    &core,
	}
}

// CreateBatch validates and creates all outbounds in one transaction, then
// publishes one core apply version after commit. DryRun returns only bounded
// safe issues and performs no writes.
func (s *OutboundBatchService) CreateBatch(req *OutboundBatchRequest, actor, idemKey string) (*OutboundBatchResult, *OutboundBatchError) {
	if actor == "" {
		return nil, &OutboundBatchError{Code: "UNAUTHORIZED", Message: "a token or panel session is required"}
	}
	idemKey = strings.TrimSpace(idemKey)
	if len(idemKey) > 200 {
		return nil, &OutboundBatchError{Code: "BAD_REQUEST", Message: "Idempotency-Key must be at most 200 characters"}
	}
	if err := outboundBatchCheckEnvelope(req); err != nil {
		if req != nil && req.DryRun {
			issues := &outboundBatchIssues{}
			issues.add(nil, err.Code, err.Message)
			res := &OutboundBatchResult{DryRun: true, Status: "preflight", Count: 0, Valid: false}
			if req != nil {
				res.Count = len(req.Outbounds)
			}
			issues.applyToResult(res)
			return res, nil
		}
		return nil, err
	}
	hash := outboundBatchHash(req)
	db := database.GetDB()
	if db == nil {
		return nil, &OutboundBatchError{Code: "INTERNAL", Message: "database is not initialized"}
	}
	if req.DryRun {
		issues := &outboundBatchIssues{}
		prepareOutboundBatch(db, req, issues)
		issues.addImplicitDefaultGuard(validateNoBoundImplicitDefaultAfterChange(db, 0, nil))
		res := &OutboundBatchResult{DryRun: true, Status: "preflight", Count: len(req.Outbounds)}
		issues.applyToResult(res)
		return res, nil
	}
	tx := db.Begin()
	if tx.Error != nil {
		return nil, &OutboundBatchError{Code: "DB_BUSY", Message: "unable to start the outbound batch transaction"}
	}
	finalized := false
	defer func() {
		if !finalized {
			_ = tx.Rollback().Error
		}
	}()
	if stored, replayErr, done := outboundBatchLoadReplayTx(tx, actor, idemKey, hash); done {
		_ = tx.Rollback().Error
		finalized = true
		return stored, replayErr
	}
	// Coordinate outbound/endpoint tag validation with the single writers and
	// import through the dedicated tag lock, not the client-name lock.
	if err := lockOutboundTagWriteTx(tx); err != nil {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to coordinate the outbound batch"}
	}
	if stored, replayErr, done := outboundBatchLoadReplayTx(tx, actor, idemKey, hash); done {
		_ = tx.Rollback().Error
		finalized = true
		return stored, replayErr
	}
	if guardErr := validateNoBoundImplicitDefaultAfterChange(tx, 0, nil); guardErr != nil {
		_ = tx.Rollback().Error
		finalized = true
		if strings.Contains(guardErr.Error(), "route.final is unset") {
			return nil, &OutboundBatchError{Code: "IMPLICIT_DEFAULT_CONFLICT", Message: implicitDefaultGuardMessage}
		}
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to verify the implicit default outbound"}
	}
	issues := &outboundBatchIssues{}
	prepared := prepareOutboundBatch(tx, req, issues)
	if issues.total > 0 {
		_ = tx.Rollback().Error
		finalized = true
		return nil, issues.error()
	}
	if len(prepared.rows) != len(req.Outbounds) || len(prepared.rows) == 0 {
		_ = tx.Rollback().Error
		finalized = true
		issues.add(nil, "INTERNAL", "unable to build every outbound in the batch")
		return nil, issues.error()
	}
	batchID, err := newBatchID()
	if err != nil {
		return nil, &OutboundBatchError{Code: "INTERNAL", Message: "unable to allocate a batch id"}
	}
	if err := saveImportedOutbounds(tx, prepared.rows); err != nil {
		_ = tx.Rollback().Error
		finalized = true
		if res, berr, ok := outboundBatchResolveConcurrent(db, actor, idemKey, hash); ok {
			return res, berr
		}
		msg := outboundBatchWriteErrorMessage(err)
		if msg == "outbound tag is already in use" {
			return nil, &OutboundBatchError{Code: "OUTBOUND_TAG_CONFLICT", Message: msg}
		}
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: msg}
	}
	items := make([]ImportItem, len(prepared.rows))
	ids := make([]uint, len(prepared.rows))
	for i, row := range prepared.rows {
		if row == nil || row.Id == 0 {
			return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to verify saved outbounds"}
		}
		ids[i] = row.Id
		items[i] = ImportItem{Index: i, OutboundTag: row.Tag, Protocol: row.Type}
	}
	state, stateErr := loadCoreApplyStateTx(tx, true)
	if stateErr != nil {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to lock the core apply version"}
	}
	if state.Version == ^uint64(0) {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "core apply version overflow; the batch was not saved"}
	}
	expectedVersion := state.Version
	predictedVersion := expectedVersion + 1
	res := &ImportResult{
		BatchID:     batchID,
		BatchStatus: "committed",
		Group:       "",
		Count:       len(items),
		Items:       items,
		Valid:       true,
		Core:        ImportCoreStatus{Status: "pending", ApplyVersion: predictedVersion},
	}
	resultJSON, err := json.Marshal(res)
	if err != nil {
		return nil, &OutboundBatchError{Code: "INTERNAL", Message: "unable to encode the outbound batch result"}
	}
	requestJSON := outboundBatchStoredRequest(len(items))
	storedKey := idemKey
	if storedKey == "" {
		storedKey = "_" + batchID
	}
	batch := &model.ImportBatch{
		BatchId:     batchID,
		Actor:       actor,
		IdemKey:     storedKey,
		RequestHash: hash,
		Group:       "",
		Count:       len(items),
		Status:      "committed",
		Request:     string(requestJSON),
		Result:      string(resultJSON),
		CreatedAt:   nowUnix(),
	}
	if err := tx.Create(batch).Error; err != nil {
		_ = tx.Rollback().Error
		finalized = true
		if res, berr, ok := outboundBatchResolveConcurrent(db, actor, idemKey, hash); ok {
			return res, berr
		}
		return nil, &OutboundBatchError{Code: "IDEMPOTENCY_CONFLICT", Message: "another request committed this batch first"}
	}
	summary := map[string]any{"batchId": batchID, "count": len(items)}
	summaryJSON, _ := json.Marshal(summary)
	if err := tx.Create(&model.Changes{
		DateTime: nowUnix(),
		Actor:    actor,
		Key:      "outbounds",
		Action:   "batch_new",
		Obj:      summaryJSON,
	}).Error; err != nil {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "unable to save the batch audit record"}
	}
	coreHandle, err := RegisterCoreApplyTx(tx, CoreApplyRequest{
		OutboundUpsertIDs: ids,
		ExpectedVersion:   &expectedVersion,
	})
	if err != nil {
		ierr := importRegisterFailure(err)
		return nil, &OutboundBatchError{Code: ierr.Code, Message: ierr.Message}
	}
	if coreHandle.Version != predictedVersion || coreHandle.Noop {
		return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "core apply registration did not match the predicted version; the batch was not saved"}
	}
	if coreApplyCommitHook != nil {
		if hookErr := coreApplyCommitHook(tx); hookErr != nil {
			return nil, &OutboundBatchError{Code: "DB_ERROR", Message: coreApplyErrorSummary(hookErr)}
		}
	}
	commitErr := importCommit(tx)
	if commitErr != nil {
		rollbackErr := tx.Rollback().Error
		finalized = true
		if rollbackErr == nil {
			return nil, &OutboundBatchError{Code: "DB_ERROR", Message: "database commit failed"}
		}
		proofBatch, proofRes, proofOK := proveImportCommit(db, batchID, actor, storedKey, hash, predictedVersion)
		if !proofOK {
			return nil, &OutboundBatchError{Code: "COMMIT_UNCERTAIN", Message: "the commit result could not be confirmed; inspect the stored data before retrying and do not repeat this batch blindly"}
		}
		if proofBatch.Status == "applied" && proofRes != nil {
			atomic.StoreInt64(&LastUpdate, nowUnix())
			return outboundBatchResultFromStored(proofBatch, proofRes, false)
		}
		if proofBatch.Status == "apply_failed" && proofRes != nil {
			atomic.StoreInt64(&LastUpdate, nowUnix())
			return outboundBatchResultFromStored(proofBatch, proofRes, false)
		}
		// Proven committed but not yet applied: fall through to one apply.
	} else {
		finalized = true
	}
	atomic.StoreInt64(&LastUpdate, nowUnix())
	applyErr := (&ImportService{}).applyAndRecord(batch, res, predictedVersion)
	if applyErr != nil {
		core := res.Core
		return nil, outboundBatchCoreStatusError(core, batchID, true, applyErr.Code)
	}
	return outboundBatchResultFromStored(batch, res, false)
}

type OutboundBatchService struct{}
