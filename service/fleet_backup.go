package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	fleetBackupsDirName       = "fleet-backups"
	fleetMaxConcurrentWorkers = 3
	fleetPreviewTokenTTL      = 15 * time.Minute
	fleetStaleThresholdSec    = 7 * 24 * 3600
)

var (
	ErrArchiveLocked = errors.New("archive is locked; unlock before deleting")
	safeTargetDirRe  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

// FleetBackupTarget represents a primary or secondary server available for backup/restore.
type FleetBackupTarget struct {
	TargetKey       string `json:"targetKey"`       // "local" | "node:<id>"
	Role            string `json:"role"`            // "primary" | "secondary"
	NodeId          uint   `json:"nodeId"`          // 0 for primary
	Name            string `json:"name"`            // display name
	GroupName       string `json:"groupName"`       // node group
	Region          string `json:"region"`          // node region
	ConnectMode     string `json:"connectMode"`     // "local" | "agent" | "pull"
	Capability      string `json:"capability"`      // "panel" | "monitor" | "relay"
	Online          bool   `json:"online"`          // primary is always online
	Enabled         bool   `json:"enabled"`         // primary is always enabled
	BackupSupported bool   `json:"backupSupported"` // monitor-only is false
	DisabledReason  string `json:"disabledReason,omitempty"`
	LastSuccessAt   int64  `json:"lastSuccessAt"`
	NeverBackedUp   bool   `json:"neverBackedUp"`
	StaleOver7Days  bool   `json:"staleOver7Days"`
	CoveredByPlan   bool   `json:"coveredByPlan"`
}

// FleetBackupCoverage summarizes backup health across all backup-capable servers.
type FleetBackupCoverage struct {
	TotalSupported int                 `json:"totalSupported"`
	NeverBackedUp  int                 `json:"neverBackedUp"`
	StaleOver7Days int                 `json:"staleOver7Days"`
	Uncovered      int                 `json:"uncovered"`
	Targets        []FleetBackupTarget `json:"targets"`
}

// FleetBackupVerifyResult reports disk integrity check outcome for an archive.
type FleetBackupVerifyResult struct {
	Valid         bool                       `json:"valid"`
	CheckedAt     int64                      `json:"checkedAt"`
	SizeBytes     int64                      `json:"sizeBytes"`
	PayloadSha256 string                     `json:"payloadSha256"`
	Tables        []database.BackupTableInfo `json:"tables"`
	Error         string                     `json:"error,omitempty"`
}

// FleetBackupBatchDeleteResult reports per-archive results of batch deletion.
type FleetBackupBatchDeleteResult struct {
	DeletedIds       []uint `json:"deletedIds"`
	SkippedLockedIds []uint `json:"skippedLockedIds"`
	NotFoundIds      []uint `json:"notFoundIds"`
}

// FleetBackupPlanView augments FleetBackupPlan with explicit allTargets flag.
type FleetBackupPlanView struct {
	model.FleetBackupPlan
	AllTargets bool `json:"allTargets"`
}

// FleetBackupRunRequest triggers an immediate backup of one or more targets.
type FleetBackupRunRequest struct {
	TargetKeys     []string `json:"targetKeys"`
	IncludeHistory bool     `json:"includeHistory"`
	Remark         string   `json:"remark"`
}

// FleetBackupRunItemResult reports per-target outcome of a centralized backup run.
type FleetBackupRunItemResult struct {
	TargetKey  string             `json:"targetKey"`
	TargetRole string             `json:"targetRole"`
	TargetName string             `json:"targetName"`
	Status     string             `json:"status"` // success | failed | skipped
	Backup     *model.FleetBackup `json:"backup,omitempty"`
	LogId      uint               `json:"logId"`
	SizeBytes  int64              `json:"sizeBytes"`
	DurationMs int64              `json:"durationMs"`
	Error      string             `json:"error,omitempty"`
}

// FleetBackupRunResult summarizes a batch backup run.
type FleetBackupRunResult struct {
	RunId   string                     `json:"runId"`
	Status  string                     `json:"status"` // success | partial | failed
	Results []FleetBackupRunItemResult `json:"results"`
}

// FleetBackupArchiveListResponse holds paginated archives and hub totals.
type FleetBackupArchiveListResponse struct {
	Items         []model.FleetBackup `json:"items"`
	Total         int64               `json:"total"`
	Page          int                 `json:"page"`
	PageSize      int                 `json:"pageSize"`
	TotalArchives int64               `json:"totalArchives"`
	TotalBytes    int64               `json:"totalBytes"`
	TargetCount   int64               `json:"targetCount"`
}

// FleetBackupLogListResponse holds paginated backup/restore logs.
type FleetBackupLogListResponse struct {
	Items    []model.FleetBackupLog `json:"items"`
	Total    int64                  `json:"total"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"pageSize"`
}

// FleetBackupPlanInput represents create/update fields for a scheduled plan.
type FleetBackupPlanInput struct {
	Name           *string  `json:"name"`
	Enabled        *bool    `json:"enabled"`
	AllTargets     *bool    `json:"allTargets"`
	TargetKeys     []string `json:"targetKeys"`
	ScheduleType   *string  `json:"scheduleType"` // daily | weekly | interval
	TimeOfDay      *string  `json:"timeOfDay"`    // HH:MM
	Weekday        *int     `json:"weekday"`      // 0..6
	IntervalHours  *int     `json:"intervalHours"`
	Timezone       *string  `json:"timezone"`
	Retention      *int     `json:"retention"`
	IncludeHistory *bool    `json:"includeHistory"`
}

// FleetRestorePreviewResult is returned by restorePreview.
type FleetRestorePreviewResult struct {
	PreviewToken     string                     `json:"previewToken"`
	ArchiveId        uint                       `json:"archiveId"`
	SourceTargetKey  string                     `json:"sourceTargetKey"`
	SourceTargetName string                     `json:"sourceTargetName"`
	TargetKey        string                     `json:"targetKey"`
	TargetRole       string                     `json:"targetRole"`
	TargetName       string                     `json:"targetName"`
	CrossTarget      bool                       `json:"crossTarget"`
	Compatible       bool                       `json:"compatible"`
	Reason           string                     `json:"reason,omitempty"`
	CurrentDBType    string                     `json:"currentDbType"`
	CurrentVersion   string                     `json:"currentVersion"`
	Manifest         database.BackupManifest    `json:"manifest"`
	Tables           []database.BackupTableInfo `json:"tables"`
	ExpiresAt        int64                      `json:"expiresAt"`
}

// FleetRestoreConfirmResult is returned by restoreConfirm.
type FleetRestoreConfirmResult struct {
	LogId      uint   `json:"logId"`
	Status     string `json:"status"`
	TargetKey  string `json:"targetKey"`
	TargetName string `json:"targetName"`
	Message    string `json:"message"`
}

// LocalRestorePreviewFunc & LocalRestoreConfirmFunc allow api/ to inject the
// existing local restorePreview/restoreConfirm flow without circular imports.
type LocalRestorePreviewFunc func(filePath string, actorID uint) (uploadID string, manifest *database.BackupManifest, currentDBType, currentVersion string, compatible bool, reason string, err error)
type LocalRestoreConfirmFunc func(uploadID string, actorID uint, actorName string) (msg string, err error)

type fleetPreviewEntry struct {
	token            string
	archiveID        uint
	targetKey        string
	targetRole       string
	targetName       string
	nodeID           uint
	actorID          uint
	upstreamUploadID string
	isLocal          bool
	expiresAt        time.Time
	timer            *time.Timer
}

var (
	fleetPreviewMu      sync.Mutex
	fleetPreviewEntries = map[string]*fleetPreviewEntry{}
	fleetPreviewTTLVar  = fleetPreviewTokenTTL
)

// SetFleetPreviewTTL overrides preview token TTL in tests.
func SetFleetPreviewTTL(d time.Duration) func() {
	fleetPreviewMu.Lock()
	old := fleetPreviewTTLVar
	fleetPreviewTTLVar = d
	fleetPreviewMu.Unlock()
	return func() {
		fleetPreviewMu.Lock()
		fleetPreviewTTLVar = old
		fleetPreviewMu.Unlock()
	}
}

type FleetBackupService struct {
	DB       *gorm.DB
	Registry *NodeRegistry
	BaseDir  string // override for isolated tests; empty uses <SUI_DB_FOLDER>/fleet-backups
}

func (s *FleetBackupService) db() *gorm.DB {
	if s != nil && s.DB != nil {
		return s.DB
	}
	return database.GetDB()
}

func (s *FleetBackupService) registry() *NodeRegistry {
	if s != nil && s.Registry != nil {
		return s.Registry
	}
	return DefaultNodeRegistry
}

func (s *FleetBackupService) baseDir() string {
	if s != nil && strings.TrimSpace(s.BaseDir) != "" {
		return filepath.Clean(s.BaseDir)
	}
	return filepath.Join(config.GetDBFolderPath(), fleetBackupsDirName)
}

func fleetRandHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func safeTargetDirName(targetKey string) (string, error) {
	dir := ""
	switch {
	case targetKey == model.FleetTargetLocal:
		dir = "local"
	case targetKey == model.FleetTargetExternal:
		dir = "external"
	case strings.HasPrefix(targetKey, "node_"):
		dir = targetKey
	case strings.HasPrefix(targetKey, "node:"):
		idStr := strings.TrimPrefix(targetKey, "node:")
		id, err := strconv.ParseUint(idStr, 10, 64)
		if err != nil || id == 0 {
			return "", fmt.Errorf("invalid target key %q", targetKey)
		}
		dir = fmt.Sprintf("node_%d", id)
	default:
		return "", fmt.Errorf("unsupported target key %q", targetKey)
	}
	if !safeTargetDirRe.MatchString(dir) {
		return "", fmt.Errorf("unsafe target directory %q", dir)
	}
	return dir, nil
}

// ResolveArchivePath safely resolves an archive's absolute path under baseDir
// and rejects any path traversal attempt.
func (s *FleetBackupService) ResolveArchivePath(archive *model.FleetBackup) (string, error) {
	if archive == nil {
		return "", errors.New("archive is nil")
	}
	name := strings.TrimSpace(archive.FileName)
	if name == "" || strings.Contains(name, "..") || filepath.IsAbs(name) {
		return "", errors.New("invalid archive file name")
	}
	base := filepath.Clean(s.baseDir())
	full := filepath.Clean(filepath.Join(base, filepath.FromSlash(name)))
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("archive path escapes backup directory")
	}
	return full, nil
}

func (s *FleetBackupService) ensureTargetDir(targetKey string) (dirName, absDir string, err error) {
	dirName, err = safeTargetDirName(targetKey)
	if err != nil {
		return "", "", err
	}
	base := s.baseDir()
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", "", err
	}
	absDir = filepath.Join(base, dirName)
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return "", "", err
	}
	return dirName, absDir, nil
}

func parseNodeTargetID(targetKey string) (isLocal bool, nodeID uint, err error) {
	k := strings.TrimSpace(targetKey)
	if k == "" || k == model.FleetTargetLocal {
		return true, 0, nil
	}
	if !strings.HasPrefix(k, "node:") {
		return false, 0, fmt.Errorf("invalid targetKey %q", k)
	}
	id, parseErr := strconv.ParseUint(strings.TrimPrefix(k, "node:"), 10, 64)
	if parseErr != nil || id == 0 {
		return false, 0, fmt.Errorf("invalid node id in targetKey %q", k)
	}
	return false, uint(id), nil
}

// ListTargets returns the primary hub server followed by all secondary nodes.
func (s *FleetBackupService) ListTargets() ([]FleetBackupTarget, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	host, _ := os.Hostname()
	localName := "主服务器 (本机)"
	if strings.TrimSpace(host) != "" {
		localName = host
	}
	targets := []FleetBackupTarget{
		{
			TargetKey:       model.FleetTargetLocal,
			Role:            model.NodeRolePrimary,
			NodeId:          0,
			Name:            localName,
			ConnectMode:     model.FleetTargetLocal,
			Capability:      model.NodeCapabilityPanel,
			Online:          true,
			Enabled:         true,
			BackupSupported: true,
		},
	}

	var nodes []model.ManagedNode
	if err := db.Order("sort_order ASC, id ASC").Find(&nodes).Error; err != nil {
		return nil, err
	}
	reg := s.registry()
	for _, n := range nodes {
		st := reg.GetState(n.NodeKey)
		online := st.Online && n.Enabled
		supported := n.ConnectMode == model.NodeConnectPull || n.Capability != model.NodeCapabilityMonitor
		reason := ""
		if !supported {
			reason = "monitor_only"
		} else if !n.Enabled {
			reason = "disabled"
		} else if !online {
			reason = "offline"
		}
		targets = append(targets, FleetBackupTarget{
			TargetKey:       fmt.Sprintf("node:%d", n.Id),
			Role:            model.NodeRoleSecondary,
			NodeId:          n.Id,
			Name:            n.Name,
			GroupName:       n.GroupName,
			Region:          n.Region,
			ConnectMode:     n.ConnectMode,
			Capability:      n.Capability,
			Online:          online,
			Enabled:         n.Enabled,
			BackupSupported: supported,
			DisabledReason:  reason,
		})
	}
	s.populateTargetHealth(db, targets)
	return targets, nil
}

func (s *FleetBackupService) populateTargetHealth(db *gorm.DB, targets []FleetBackupTarget) {
	if db == nil || len(targets) == 0 {
		return
	}
	// Latest successful backup archive timestamp per target_key (excluding upload-only external).
	var lastRows []struct {
		TargetKey string
		LastAt    int64
	}
	_ = db.Model(&model.FleetBackup{}).
		Select("target_key, MAX(created_at) AS last_at").
		Where("trigger IN ?", []string{model.FleetTriggerManual, model.FleetTriggerScheduled}).
		Group("target_key").
		Scan(&lastRows).Error
	lastMap := make(map[string]int64, len(lastRows))
	for _, r := range lastRows {
		lastMap[r.TargetKey] = r.LastAt
	}

	// Coverage by enabled plans (including dynamic allTargets ["*"]).
	var plans []model.FleetBackupPlan
	_ = db.Where("enabled = ?", true).Find(&plans).Error
	coveredAll := false
	coveredKeys := map[string]bool{}
	for _, p := range plans {
		keys := ParsePlanTargets(p.TargetsJson)
		for _, k := range keys {
			if k == model.FleetTargetAll {
				coveredAll = true
			} else {
				coveredKeys[k] = true
			}
		}
	}

	cutoff := time.Now().Unix() - fleetStaleThresholdSec
	for i := range targets {
		if !targets[i].BackupSupported {
			continue
		}
		lastAt := lastMap[targets[i].TargetKey]
		targets[i].LastSuccessAt = lastAt
		targets[i].NeverBackedUp = lastAt == 0
		targets[i].StaleOver7Days = lastAt > 0 && lastAt < cutoff
		targets[i].CoveredByPlan = coveredAll || coveredKeys[targets[i].TargetKey]
	}
}

// GetCoverage summarizes backup health across all backup-capable targets.
func (s *FleetBackupService) GetCoverage() (*FleetBackupCoverage, error) {
	targets, err := s.ListTargets()
	if err != nil {
		return nil, err
	}
	out := &FleetBackupCoverage{Targets: targets}
	for _, t := range targets {
		if !t.BackupSupported {
			continue
		}
		out.TotalSupported++
		if t.NeverBackedUp {
			out.NeverBackedUp++
		} else if t.StaleOver7Days {
			out.StaleOver7Days++
		}
		if !t.CoveredByPlan {
			out.Uncovered++
		}
	}
	return out, nil
}

// RunBackup executes a centralized backup across one or more target keys.
// A failure on one server never aborts other servers.
func (s *FleetBackupService) RunBackup(ctx context.Context, req FleetBackupRunRequest, actor, trigger string, planID uint, planName string, retention int) (*FleetBackupRunResult, error) {
	if len(req.TargetKeys) == 0 {
		return nil, errors.New("at least one targetKey is required")
	}
	if trigger != model.FleetTriggerScheduled {
		trigger = model.FleetTriggerManual
	}
	// Deduplicate target keys preserving order.
	seen := map[string]bool{}
	keys := make([]string, 0, len(req.TargetKeys))
	for _, k := range req.TargetKeys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		keys = append(keys, trimmed)
	}
	if len(keys) == 0 {
		return nil, errors.New("at least one valid targetKey is required")
	}

	runID := "bk_" + strconv.FormatInt(time.Now().Unix(), 10) + "_" + fleetRandHex(4)
	results := make([]FleetBackupRunItemResult, len(keys))
	sem := make(chan struct{}, fleetMaxConcurrentWorkers)
	var wg sync.WaitGroup

	for idx, key := range keys {
		wg.Add(1)
		go func(i int, targetKey string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = s.backupSingleTarget(ctx, runID, targetKey, req.IncludeHistory, strings.TrimSpace(req.Remark), actor, trigger, planID, planName, retention)
		}(idx, key)
	}
	wg.Wait()

	okCount, failCount := 0, 0
	for _, r := range results {
		if r.Status == model.FleetStatusSuccess {
			okCount++
		} else {
			failCount++
		}
	}
	status := model.FleetStatusSuccess
	switch {
	case okCount == 0 && failCount > 0:
		status = model.FleetStatusFailed
	case okCount > 0 && failCount > 0:
		status = model.FleetStatusPartial
	}
	return &FleetBackupRunResult{
		RunId:   runID,
		Status:  status,
		Results: results,
	}, nil
}

func (s *FleetBackupService) backupSingleTarget(ctx context.Context, runID, targetKey string, includeHistory bool, remark, actor, trigger string, planID uint, planName string, retention int) FleetBackupRunItemResult {
	started := time.Now()
	logRow := model.FleetBackupLog{
		RunId:     runID,
		Action:    model.FleetActionBackup,
		Trigger:   trigger,
		PlanId:    planID,
		PlanName:  planName,
		TargetKey: targetKey,
		Status:    model.FleetStatusRunning,
		Actor:     actor,
		StartedAt: started.Unix(),
	}

	isLocal, nodeID, parseErr := parseNodeTargetID(targetKey)
	if parseErr != nil {
		logRow.TargetRole = model.NodeRoleSecondary
		logRow.TargetName = targetKey
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "invalid target", parseErr.Error())
	}

	db := s.db()
	if db == nil {
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "database closed", "database is not open")
	}

	var node model.ManagedNode
	if isLocal {
		logRow.TargetRole = model.NodeRolePrimary
		host, _ := os.Hostname()
		if strings.TrimSpace(host) != "" {
			logRow.TargetName = host
		} else {
			logRow.TargetName = "Primary Hub"
		}
		logRow.NodeId = 0
	} else {
		logRow.TargetRole = model.NodeRoleSecondary
		logRow.NodeId = nodeID
		if err := db.First(&node, nodeID).Error; err != nil {
			logRow.TargetName = targetKey
			return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "node not found", err.Error())
		}
		logRow.TargetName = node.Name
		if !node.Enabled {
			return s.finishLog(logRow, started, model.FleetStatusSkipped, 0, 0, "node disabled", "node is disabled")
		}
		if node.ConnectMode == model.NodeConnectAgent && node.Capability == model.NodeCapabilityMonitor {
			return s.finishLog(logRow, started, model.FleetStatusSkipped, 0, 0, "monitor-only node has no database", "monitor-only node does not support backup")
		}
	}

	dirName, absDir, dirErr := s.ensureTargetDir(targetKey)
	if dirErr != nil {
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "storage error", dirErr.Error())
	}

	tmpFile, tmpErr := os.CreateTemp(absDir, ".tmp-*.suibak")
	if tmpErr != nil {
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "temp file error", tmpErr.Error())
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	exclude := "stats,changes"
	if includeHistory {
		exclude = ""
	}

	var fetchErr error
	if isLocal {
		fetchErr = WithDatabaseOperation(func() error {
			dbType, typeErr := config.GetDBType()
			if typeErr != nil {
				return typeErr
			}
			_, buildErr := database.BuildBackupFromDB(db, dbType, exclude, tmpFile)
			return buildErr
		})
		_ = tmpFile.Close()
	} else {
		_ = tmpFile.Close()
		fetchErr = s.downloadRemoteBackup(ctx, &node, exclude, actor, tmpPath)
	}
	if fetchErr != nil {
		cleanupTmp()
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "backup fetch failed", fetchErr.Error())
	}

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		cleanupTmp()
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "chmod failed", err.Error())
	}

	// Strictly verify archive integrity on the primary hub before committing.
	manifest, inspectErr := database.InspectBackup(tmpPath)
	if inspectErr != nil {
		cleanupTmp()
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "backup verification failed", inspectErr.Error())
	}
	stat, statErr := os.Stat(tmpPath)
	if statErr != nil {
		cleanupTmp()
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "stat failed", statErr.Error())
	}

	baseName := fmt.Sprintf("%s-%d-%s.suibak", trigger, started.Unix(), fleetRandHex(4))
	finalAbs := filepath.Join(absDir, baseName)
	relName := filepath.ToSlash(filepath.Join(dirName, baseName))
	if err := os.Rename(tmpPath, finalAbs); err != nil {
		cleanupTmp()
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "commit archive failed", err.Error())
	}

	tablesJSON, _ := json.Marshal(manifest.Tables)
	archive := model.FleetBackup{
		BackupUid:      "arc_" + fleetRandHex(8),
		TargetKey:      targetKey,
		TargetRole:     logRow.TargetRole,
		TargetName:     logRow.TargetName,
		NodeId:         logRow.NodeId,
		PlanId:         planID,
		Trigger:        trigger,
		FileName:       relName,
		SizeBytes:      stat.Size(),
		PayloadSha256:  manifest.PayloadSHA256,
		DbType:         manifest.DBType,
		SchemaVersion:  manifest.SchemaVersion,
		SchemaLayout:   manifest.SchemaLayout,
		IncludeHistory: includeHistory,
		TablesSummary:  string(tablesJSON),
		Remark:         remark,
		CreatedAt:      started.Unix(),
	}
	if err := db.Create(&archive).Error; err != nil {
		_ = os.Remove(finalAbs)
		return s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "save archive metadata failed", err.Error())
	}

	// Retention pruning ONLY removes excess scheduled archives for this target;
	// manual archives are NEVER deleted by scheduled rotation.
	if trigger == model.FleetTriggerScheduled && retention > 0 {
		s.pruneScheduledArchives(targetKey, retention)
	}

	res := s.finishLog(logRow, started, model.FleetStatusSuccess, archive.Id, archive.SizeBytes, "backup completed", "")
	res.Backup = &archive
	return res
}

func (s *FleetBackupService) finishLog(row model.FleetBackupLog, started time.Time, status string, backupID uint, sizeBytes int64, msg, errDetail string) FleetBackupRunItemResult {
	finished := time.Now()
	row.Status = status
	row.BackupId = backupID
	row.SizeBytes = sizeBytes
	row.DurationMs = finished.Sub(started).Milliseconds()
	row.Message = truncateString(msg, 500)
	row.ErrorDetail = truncateString(errDetail, 1000)
	row.FinishedAt = finished.Unix()
	if db := s.db(); db != nil {
		_ = db.Create(&row).Error
	}
	return FleetBackupRunItemResult{
		TargetKey:  row.TargetKey,
		TargetRole: row.TargetRole,
		TargetName: row.TargetName,
		Status:     status,
		LogId:      row.Id,
		SizeBytes:  sizeBytes,
		DurationMs: row.DurationMs,
		Error:      row.ErrorDetail,
	}
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func (s *FleetBackupService) pruneScheduledArchives(targetKey string, keep int) {
	if keep <= 0 {
		return
	}
	db := s.db()
	if db == nil {
		return
	}
	var rows []model.FleetBackup
	if err := db.Where("target_key = ? AND trigger = ? AND locked = ?", targetKey, model.FleetTriggerScheduled, false).
		Order("created_at DESC, id DESC").Find(&rows).Error; err != nil {
		return
	}
	if len(rows) <= keep {
		return
	}
	for i := keep; i < len(rows); i++ {
		if path, err := s.ResolveArchivePath(&rows[i]); err == nil {
			_ = os.Remove(path)
		}
		_ = db.Delete(&model.FleetBackup{}, rows[i].Id).Error
	}
}

func (s *FleetBackupService) nodeHTTPClient(node *model.ManagedNode, timeout time.Duration) (client *http.Client, baseURL string, token string, err error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	switch node.ConnectMode {
	case model.NodeConnectAgent:
		nodeKey := node.NodeKey
		if !s.registry().GetState(nodeKey).Online {
			return nil, "", "", ErrNodeOffline
		}
		tr := &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return s.registry().OpenStream(nodeKey)
			},
		}
		return &http.Client{Timeout: timeout, Transport: tr}, "http://node-tunnel", "", nil
	case model.NodeConnectPull:
		validURL, uErr := validatePullURL(node.ApiUrl)
		if uErr != nil {
			return nil, "", "", uErr
		}
		tr := &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: node.SkipTlsVerify}, // #nosec G402 -- explicit per-node config
		}
		client = &http.Client{
			Timeout:   timeout,
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					return http.ErrUseLastResponse
				}
				return nil
			},
		}
		return client, validURL, node.ApiToken, nil
	default:
		return nil, "", "", fmt.Errorf("unsupported connect mode %q", node.ConnectMode)
	}
}

func (s *FleetBackupService) downloadRemoteBackup(ctx context.Context, node *model.ManagedNode, exclude, actor, dstPath string) error {
	client, baseURL, token, err := s.nodeHTTPClient(node, 2*time.Minute)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()

	targetURL := strings.TrimRight(baseURL, "/") + "/getdb"
	if exclude != "" {
		targetURL += "?exclude=" + url.QueryEscape(exclude)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-SUI-Proxy-Hop", "1")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if actor != "" {
		req.Header.Set("X-SUI-Hub-User", actor)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("remote getdb HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	// Reject JSON error envelopes returned with HTTP 200.
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") || strings.Contains(ct, "text/html") {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("remote getdb returned unexpected %s: %s", ct, strings.TrimSpace(string(msg)))
	}

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// ListArchives returns paginated archives along with hub-wide summary stats.
func (s *FleetBackupService) ListArchives(page, pageSize int, targetKey, trigger, search string) (*FleetBackupArchiveListResponse, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	q := db.Model(&model.FleetBackup{})
	if k := strings.TrimSpace(targetKey); k != "" {
		q = q.Where("target_key = ?", k)
	}
	if tr := strings.TrimSpace(trigger); tr != "" {
		q = q.Where("trigger = ?", tr)
	}
	if sq := strings.TrimSpace(search); sq != "" {
		like := "%" + sq + "%"
		q = q.Where("target_name LIKE ? OR remark LIKE ? OR payload_sha256 LIKE ? OR file_name LIKE ?", like, like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var items []model.FleetBackup
	if err := q.Order("created_at DESC, id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, err
	}

	var totalArchives, totalBytes, targetCount int64
	db.Model(&model.FleetBackup{}).Count(&totalArchives)
	db.Model(&model.FleetBackup{}).Select("COALESCE(SUM(size_bytes),0)").Scan(&totalBytes)
	db.Model(&model.FleetBackup{}).Select("COUNT(DISTINCT target_key)").Scan(&targetCount)

	return &FleetBackupArchiveListResponse{
		Items:         items,
		Total:         total,
		Page:          page,
		PageSize:      pageSize,
		TotalArchives: totalArchives,
		TotalBytes:    totalBytes,
		TargetCount:   targetCount,
	}, nil
}

func (s *FleetBackupService) GetArchive(id uint) (*model.FleetBackup, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var row model.FleetBackup
	if err := db.First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *FleetBackupService) DeleteArchive(id uint) error {
	row, err := s.GetArchive(id)
	if err != nil {
		return err
	}
	if row.Locked {
		return ErrArchiveLocked
	}
	if path, pErr := s.ResolveArchivePath(row); pErr == nil {
		_ = os.Remove(path)
	}
	return s.db().Delete(&model.FleetBackup{}, id).Error
}

// UpdateArchive updates lock state and/or remark on an existing archive.
func (s *FleetBackupService) UpdateArchive(id uint, locked *bool, remark *string) (*model.FleetBackup, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var row model.FleetBackup
	if err := db.First(&row, id).Error; err != nil {
		return nil, err
	}
	updates := map[string]any{}
	if locked != nil {
		updates["locked"] = *locked
		row.Locked = *locked
	}
	if remark != nil {
		r := truncateString(strings.TrimSpace(*remark), 500)
		updates["remark"] = r
		row.Remark = r
	}
	if len(updates) > 0 {
		if err := db.Model(&model.FleetBackup{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return nil, err
		}
	}
	return &row, nil
}

// BatchDeleteArchives deletes unlocked archives and skips locked or missing ones.
func (s *FleetBackupService) BatchDeleteArchives(ids []uint) (*FleetBackupBatchDeleteResult, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	res := &FleetBackupBatchDeleteResult{
		DeletedIds:       []uint{},
		SkippedLockedIds: []uint{},
		NotFoundIds:      []uint{},
	}
	seen := map[uint]bool{}
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		var row model.FleetBackup
		if err := db.First(&row, id).Error; err != nil {
			res.NotFoundIds = append(res.NotFoundIds, id)
			continue
		}
		if row.Locked {
			res.SkippedLockedIds = append(res.SkippedLockedIds, id)
			continue
		}
		if path, pErr := s.ResolveArchivePath(&row); pErr == nil {
			_ = os.Remove(path)
		}
		if err := db.Delete(&model.FleetBackup{}, id).Error; err == nil {
			res.DeletedIds = append(res.DeletedIds, id)
		}
	}
	return res, nil
}

// VerifyArchive validates file existence, byte size, .suibak structure, and SHA256.
func (s *FleetBackupService) VerifyArchive(id uint) (*FleetBackupVerifyResult, error) {
	row, err := s.GetArchive(id)
	if err != nil {
		return nil, err
	}
	checkedAt := time.Now().Unix()
	absPath, err := s.ResolveArchivePath(row)
	if err != nil {
		return &FleetBackupVerifyResult{Valid: false, CheckedAt: checkedAt, Error: err.Error()}, nil
	}
	stat, err := os.Stat(absPath)
	if err != nil {
		return &FleetBackupVerifyResult{Valid: false, CheckedAt: checkedAt, Error: "backup file missing on disk: " + err.Error()}, nil
	}
	if row.SizeBytes > 0 && stat.Size() != row.SizeBytes {
		return &FleetBackupVerifyResult{
			Valid:     false,
			CheckedAt: checkedAt,
			SizeBytes: stat.Size(),
			Error:     fmt.Sprintf("file size mismatch: disk=%d expected=%d", stat.Size(), row.SizeBytes),
		}, nil
	}
	manifest, err := database.InspectBackup(absPath)
	if err != nil {
		return &FleetBackupVerifyResult{
			Valid:     false,
			CheckedAt: checkedAt,
			SizeBytes: stat.Size(),
			Error:     "invalid archive: " + err.Error(),
		}, nil
	}
	if row.PayloadSha256 != "" && manifest.PayloadSHA256 != row.PayloadSha256 {
		return &FleetBackupVerifyResult{
			Valid:         false,
			CheckedAt:     checkedAt,
			SizeBytes:     stat.Size(),
			PayloadSha256: manifest.PayloadSHA256,
			Error:         "payload SHA256 mismatch (file may be tampered or corrupted)",
		}, nil
	}
	return &FleetBackupVerifyResult{
		Valid:         true,
		CheckedAt:     checkedAt,
		SizeBytes:     stat.Size(),
		PayloadSha256: manifest.PayloadSHA256,
		Tables:        manifest.Tables,
	}, nil
}

// ImportUploadedArchive validates an uploaded temp .suibak file, stores it
// atomically under the controlled fleet-backups directory, and records metadata + log.
func (s *FleetBackupService) ImportUploadedArchive(tmpPath, targetKey, remark, actor string) (*model.FleetBackup, error) {
	started := time.Now()
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	tk := strings.TrimSpace(targetKey)
	var (
		role   string
		name   string
		nodeID uint
	)
	if tk == "" || tk == model.FleetTargetExternal {
		tk = model.FleetTargetExternal
		role = model.NodeRoleExternal
		name = "外部导入"
	} else if tk == model.FleetTargetLocal {
		role = model.NodeRolePrimary
		host, _ := os.Hostname()
		if strings.TrimSpace(host) != "" {
			name = host
		} else {
			name = "Primary Hub"
		}
	} else {
		isLocal, nid, err := parseNodeTargetID(tk)
		if err != nil {
			return nil, err
		}
		if isLocal {
			role = model.NodeRolePrimary
			name = "Primary Hub"
		} else {
			var node model.ManagedNode
			if err := db.First(&node, nid).Error; err != nil {
				return nil, fmt.Errorf("target node not found: %w", err)
			}
			role = model.NodeRoleSecondary
			name = node.Name
			nodeID = node.Id
		}
	}

	logRow := model.FleetBackupLog{
		RunId:      "upl_" + strconv.FormatInt(started.Unix(), 10) + "_" + fleetRandHex(4),
		Action:     model.FleetActionBackup,
		Trigger:    model.FleetTriggerUpload,
		TargetKey:  tk,
		TargetRole: role,
		TargetName: name,
		NodeId:     nodeID,
		Status:     model.FleetStatusRunning,
		Actor:      actor,
		StartedAt:  started.Unix(),
	}

	manifest, inspectErr := database.InspectBackup(tmpPath)
	if inspectErr != nil {
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "uploaded backup verification failed", inspectErr.Error())
		return nil, fmt.Errorf("invalid .suibak file: %w", inspectErr)
	}
	dirName, absDir, err := s.ensureTargetDir(tk)
	if err != nil {
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "storage error", err.Error())
		return nil, err
	}
	baseName := fmt.Sprintf("upload-%d-%s.suibak", started.Unix(), fleetRandHex(4))
	finalAbs := filepath.Join(absDir, baseName)
	relName := filepath.ToSlash(filepath.Join(dirName, baseName))

	// Copy then remove (works across tmpfs and DB volume filesystems).
	src, err := os.Open(tmpPath)
	if err != nil {
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "open temp upload failed", err.Error())
		return nil, err
	}
	dst, err := os.OpenFile(finalAbs, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		_ = src.Close()
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "create archive file failed", err.Error())
		return nil, err
	}
	size, copyErr := io.Copy(dst, src)
	_ = src.Close()
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(finalAbs)
		errOut := copyErr
		if errOut == nil {
			errOut = closeErr
		}
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "write archive failed", errOut.Error())
		return nil, errOut
	}

	tablesJSON, _ := json.Marshal(manifest.Tables)
	archive := model.FleetBackup{
		BackupUid:      "arc_" + fleetRandHex(8),
		TargetKey:      tk,
		TargetRole:     role,
		TargetName:     name,
		NodeId:         nodeID,
		PlanId:         0,
		Trigger:        model.FleetTriggerUpload,
		FileName:       relName,
		SizeBytes:      size,
		PayloadSha256:  manifest.PayloadSHA256,
		DbType:         manifest.DBType,
		SchemaVersion:  manifest.SchemaVersion,
		SchemaLayout:   manifest.SchemaLayout,
		IncludeHistory: !sliceContains(manifest.Excluded, "stats"),
		TablesSummary:  string(tablesJSON),
		Remark:         truncateString(strings.TrimSpace(remark), 500),
		CreatedAt:      started.Unix(),
	}
	if err := db.Create(&archive).Error; err != nil {
		_ = os.Remove(finalAbs)
		s.finishLog(logRow, started, model.FleetStatusFailed, 0, 0, "save archive metadata failed", err.Error())
		return nil, err
	}
	s.finishLog(logRow, started, model.FleetStatusSuccess, archive.Id, archive.SizeBytes, "uploaded backup imported", "")
	return &archive, nil
}

func sliceContains(arr []string, target string) bool {
	for _, s := range arr {
		if s == target {
			return true
		}
	}
	return false
}

func (s *FleetBackupService) ListLogs(page, pageSize int, action, status, targetKey, trigger, runId string) (*FleetBackupLogListResponse, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 200 {
		pageSize = 20
	}
	q := db.Model(&model.FleetBackupLog{})
	if a := strings.TrimSpace(action); a != "" {
		q = q.Where("action = ?", a)
	}
	if st := strings.TrimSpace(status); st != "" {
		q = q.Where("status = ?", st)
	}
	if k := strings.TrimSpace(targetKey); k != "" {
		q = q.Where("target_key = ?", k)
	}
	if tr := strings.TrimSpace(trigger); tr != "" {
		q = q.Where("trigger = ?", tr)
	}
	if rid := strings.TrimSpace(runId); rid != "" {
		q = q.Where("run_id = ?", rid)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var items []model.FleetBackupLog
	if err := q.Order("started_at DESC, id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, err
	}
	return &FleetBackupLogListResponse{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// PruneLogs deletes fleet_backup_logs entries older than olderThanDays (0..365).
func (s *FleetBackupService) PruneLogs(olderThanDays int) (int64, error) {
	db := s.db()
	if db == nil {
		return 0, errors.New("database is not open")
	}
	if olderThanDays < 0 || olderThanDays > 365 {
		return 0, errors.New("olderThanDays must be 0..365")
	}
	cutoff := time.Now().Unix() - int64(olderThanDays)*86400
	if olderThanDays == 0 {
		cutoff = time.Now().Unix() + 1
	}
	tx := db.Where("started_at < ?", cutoff).Delete(&model.FleetBackupLog{})
	return tx.RowsAffected, tx.Error
}

// ComputeNextRunAt computes the next Unix timestamp strictly after `now` for a plan.
func ComputeNextRunAt(plan *model.FleetBackupPlan, now time.Time) int64 {
	if plan == nil || !plan.Enabled {
		return 0
	}
	loc := time.Local
	if tz := strings.TrimSpace(plan.Timezone); tz != "" {
		if loaded, err := time.LoadLocation(tz); err == nil {
			loc = loaded
		}
	}
	base := now.In(loc)

	switch plan.ScheduleType {
	case model.FleetScheduleInterval:
		hours := plan.IntervalHours
		if hours < 1 {
			hours = 1
		} else if hours > 168 {
			hours = 168
		}
		return base.Add(time.Duration(hours) * time.Hour).Unix()
	case model.FleetScheduleWeekly:
		hour, min := parseTimeOfDay(plan.TimeOfDay)
		wd := plan.Weekday
		if wd < 0 || wd > 6 {
			wd = 0
		}
		cand := time.Date(base.Year(), base.Month(), base.Day(), hour, min, 0, 0, loc)
		daysAhead := (wd - int(cand.Weekday()) + 7) % 7
		cand = cand.AddDate(0, 0, daysAhead)
		if !cand.After(base) {
			cand = cand.AddDate(0, 0, 7)
		}
		return cand.Unix()
	default: // daily
		hour, min := parseTimeOfDay(plan.TimeOfDay)
		cand := time.Date(base.Year(), base.Month(), base.Day(), hour, min, 0, 0, loc)
		if !cand.After(base) {
			cand = cand.AddDate(0, 0, 1)
		}
		return cand.Unix()
	}
}

func parseTimeOfDay(raw string) (hour, min int) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 3, 0
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 3, 0
	}
	return h, m
}

// ParsePlanTargets decodes TargetsJson into a string slice.
func ParsePlanTargets(raw string) []string {
	var out []string
	if json.Unmarshal([]byte(raw), &out) != nil {
		return []string{}
	}
	return out
}

func planUsesAllTargets(targetsJSON string) bool {
	for _, k := range ParsePlanTargets(targetsJSON) {
		if k == model.FleetTargetAll {
			return true
		}
	}
	return false
}

func toPlanView(p model.FleetBackupPlan) FleetBackupPlanView {
	return FleetBackupPlanView{
		FleetBackupPlan: p,
		AllTargets:      planUsesAllTargets(p.TargetsJson),
	}
}

func (s *FleetBackupService) ListPlans() ([]FleetBackupPlanView, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var rows []model.FleetBackupPlan
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	views := make([]FleetBackupPlanView, 0, len(rows))
	for _, r := range rows {
		views = append(views, toPlanView(r))
	}
	return views, nil
}

func (s *FleetBackupService) CreatePlan(in FleetBackupPlanInput) (*model.FleetBackupPlan, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		return nil, errors.New("plan name is required")
	}
	allTargets := in.AllTargets != nil && *in.AllTargets
	if allTargets {
		in.TargetKeys = []string{model.FleetTargetAll}
	}
	if len(in.TargetKeys) == 0 {
		return nil, errors.New("at least one target server is required")
	}
	sched := model.FleetScheduleDaily
	if in.ScheduleType != nil && strings.TrimSpace(*in.ScheduleType) != "" {
		sched = strings.ToLower(strings.TrimSpace(*in.ScheduleType))
	}
	if sched != model.FleetScheduleDaily && sched != model.FleetScheduleWeekly && sched != model.FleetScheduleInterval {
		return nil, fmt.Errorf("unsupported scheduleType %q", sched)
	}
	timeOfDay := "03:00"
	if in.TimeOfDay != nil && strings.TrimSpace(*in.TimeOfDay) != "" {
		timeOfDay = strings.TrimSpace(*in.TimeOfDay)
	}
	weekday := 0
	if in.Weekday != nil {
		weekday = *in.Weekday
		if weekday < 0 || weekday > 6 {
			return nil, errors.New("weekday must be 0..6")
		}
	}
	intervalHours := 24
	if in.IntervalHours != nil {
		intervalHours = *in.IntervalHours
		if intervalHours < 1 || intervalHours > 168 {
			return nil, errors.New("intervalHours must be 1..168")
		}
	}
	tz := ""
	if in.Timezone != nil {
		tz = strings.TrimSpace(*in.Timezone)
		if tz != "" {
			if _, err := time.LoadLocation(tz); err != nil {
				return nil, fmt.Errorf("invalid timezone %q", tz)
			}
		}
	}
	retention := 7
	if in.Retention != nil {
		retention = *in.Retention
		if retention < 1 || retention > 100 {
			return nil, errors.New("retention must be 1..100")
		}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	includeHistory := false
	if in.IncludeHistory != nil {
		includeHistory = *in.IncludeHistory
	}
	targetsJSON, _ := json.Marshal(in.TargetKeys)
	now := time.Now()
	plan := &model.FleetBackupPlan{
		Name:           strings.TrimSpace(*in.Name),
		Enabled:        enabled,
		TargetsJson:    string(targetsJSON),
		ScheduleType:   sched,
		TimeOfDay:      timeOfDay,
		Weekday:        weekday,
		IntervalHours:  intervalHours,
		Timezone:       tz,
		Retention:      retention,
		IncludeHistory: includeHistory,
		CreatedAt:      now.Unix(),
		UpdatedAt:      now.Unix(),
	}
	plan.NextRunAt = ComputeNextRunAt(plan, now)
	if err := db.Create(plan).Error; err != nil {
		return nil, err
	}
	return plan, nil
}

func (s *FleetBackupService) UpdatePlan(id uint, in FleetBackupPlanInput) (*model.FleetBackupPlan, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var plan model.FleetBackupPlan
	if err := db.First(&plan, id).Error; err != nil {
		return nil, err
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return nil, errors.New("plan name cannot be empty")
		}
		plan.Name = name
	}
	if in.Enabled != nil {
		plan.Enabled = *in.Enabled
	}
	if in.AllTargets != nil && *in.AllTargets {
		b, _ := json.Marshal([]string{model.FleetTargetAll})
		plan.TargetsJson = string(b)
	} else if in.TargetKeys != nil {
		if len(in.TargetKeys) == 0 {
			return nil, errors.New("at least one target server is required")
		}
		b, _ := json.Marshal(in.TargetKeys)
		plan.TargetsJson = string(b)
	} else if in.AllTargets != nil && !*in.AllTargets && planUsesAllTargets(plan.TargetsJson) {
		return nil, errors.New("targetKeys required when disabling allTargets")
	}
	if in.ScheduleType != nil {
		sched := strings.ToLower(strings.TrimSpace(*in.ScheduleType))
		if sched != model.FleetScheduleDaily && sched != model.FleetScheduleWeekly && sched != model.FleetScheduleInterval {
			return nil, fmt.Errorf("unsupported scheduleType %q", sched)
		}
		plan.ScheduleType = sched
	}
	if in.TimeOfDay != nil {
		plan.TimeOfDay = strings.TrimSpace(*in.TimeOfDay)
	}
	if in.Weekday != nil {
		if *in.Weekday < 0 || *in.Weekday > 6 {
			return nil, errors.New("weekday must be 0..6")
		}
		plan.Weekday = *in.Weekday
	}
	if in.IntervalHours != nil {
		if *in.IntervalHours < 1 || *in.IntervalHours > 168 {
			return nil, errors.New("intervalHours must be 1..168")
		}
		plan.IntervalHours = *in.IntervalHours
	}
	if in.Timezone != nil {
		tz := strings.TrimSpace(*in.Timezone)
		if tz != "" {
			if _, err := time.LoadLocation(tz); err != nil {
				return nil, fmt.Errorf("invalid timezone %q", tz)
			}
		}
		plan.Timezone = tz
	}
	if in.Retention != nil {
		if *in.Retention < 1 || *in.Retention > 100 {
			return nil, errors.New("retention must be 1..100")
		}
		plan.Retention = *in.Retention
	}
	if in.IncludeHistory != nil {
		plan.IncludeHistory = *in.IncludeHistory
	}
	now := time.Now()
	plan.NextRunAt = ComputeNextRunAt(&plan, now)
	plan.UpdatedAt = now.Unix()
	if err := db.Save(&plan).Error; err != nil {
		return nil, err
	}
	return &plan, nil
}

func (s *FleetBackupService) DeletePlan(id uint) error {
	db := s.db()
	if db == nil {
		return errors.New("database is not open")
	}
	return db.Delete(&model.FleetBackupPlan{}, id).Error
}

func (s *FleetBackupService) RunPlanNow(ctx context.Context, id uint, actor string) (*FleetBackupRunResult, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var plan model.FleetBackupPlan
	if err := db.First(&plan, id).Error; err != nil {
		return nil, err
	}
	targets := ParsePlanTargets(plan.TargetsJson)
	if planUsesAllTargets(plan.TargetsJson) {
		all, tErr := s.ListTargets()
		if tErr != nil {
			return nil, tErr
		}
		targets = make([]string, 0, len(all))
		for _, tgt := range all {
			if tgt.BackupSupported {
				targets = append(targets, tgt.TargetKey)
			}
		}
	}
	res, err := s.RunBackup(ctx, FleetBackupRunRequest{
		TargetKeys:     targets,
		IncludeHistory: plan.IncludeHistory,
		Remark:         "plan:" + plan.Name,
	}, actor, model.FleetTriggerScheduled, plan.Id, plan.Name, plan.Retention)
	if err != nil {
		return nil, err
	}
	lastErr := ""
	for _, item := range res.Results {
		if item.Error != "" {
			lastErr = item.TargetName + ": " + item.Error
			break
		}
	}
	now := time.Now()
	_ = db.Model(&model.FleetBackupPlan{}).Where("id = ?", plan.Id).Updates(map[string]any{
		"last_run_at": now.Unix(),
		"last_status": res.Status,
		"last_error":  truncateString(lastErr, 500),
		"next_run_at": ComputeNextRunAt(&plan, now),
		"updated_at":  now.Unix(),
	}).Error
	return res, nil
}

type apiMsgEnvelope struct {
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

// PrepareRestorePreview verifies the archive on disk, previews it on the target
// (local or remote secondary via yamux/Pull), and issues a one-time previewToken.
func (s *FleetBackupService) PrepareRestorePreview(
	ctx context.Context,
	archiveID uint,
	targetKey string,
	actorID uint,
	actorName string,
	localFn LocalRestorePreviewFunc,
) (*FleetRestorePreviewResult, error) {
	archive, err := s.GetArchive(archiveID)
	if err != nil {
		return nil, err
	}
	absPath, err := s.ResolveArchivePath(archive)
	if err != nil {
		return nil, err
	}
	if _, err := database.InspectBackup(absPath); err != nil {
		return nil, fmt.Errorf("archive verification failed: %w", err)
	}
	if strings.TrimSpace(targetKey) == "" {
		targetKey = archive.TargetKey
	}
	isLocal, nodeID, err := parseNodeTargetID(targetKey)
	if err != nil {
		return nil, err
	}

	var (
		uploadID       string
		manifest       *database.BackupManifest
		currentDBType  string
		currentVersion string
		compatible     bool
		reason         string
		targetRole     string
		targetName     string
	)

	if isLocal {
		targetRole = model.NodeRolePrimary
		host, _ := os.Hostname()
		if strings.TrimSpace(host) != "" {
			targetName = host
		} else {
			targetName = "Primary Hub"
		}
		if localFn == nil {
			return nil, errors.New("local restore preview handler is unavailable")
		}
		uploadID, manifest, currentDBType, currentVersion, compatible, reason, err = localFn(absPath, actorID)
		if err != nil {
			return nil, err
		}
	} else {
		var node model.ManagedNode
		if err := s.db().First(&node, nodeID).Error; err != nil {
			return nil, err
		}
		if !node.Enabled {
			return nil, errors.New("target node is disabled")
		}
		if node.ConnectMode == model.NodeConnectAgent && node.Capability == model.NodeCapabilityMonitor {
			return nil, errors.New("monitor-only node does not support restore")
		}
		targetRole = model.NodeRoleSecondary
		targetName = node.Name
		uploadID, manifest, currentDBType, currentVersion, compatible, reason, err = s.remoteRestorePreview(ctx, &node, absPath, actorName)
		if err != nil {
			return nil, err
		}
	}

	fleetPreviewMu.Lock()
	ttl := fleetPreviewTTLVar
	fleetPreviewMu.Unlock()
	token := "rpv_" + fleetRandHex(16)
	expires := time.Now().Add(ttl)
	entry := &fleetPreviewEntry{
		token:            token,
		archiveID:        archive.Id,
		targetKey:        targetKey,
		targetRole:       targetRole,
		targetName:       targetName,
		nodeID:           nodeID,
		actorID:          actorID,
		upstreamUploadID: uploadID,
		isLocal:          isLocal,
		expiresAt:        expires,
	}
	entry.timer = time.AfterFunc(ttl, func() {
		fleetPreviewMu.Lock()
		delete(fleetPreviewEntries, token)
		fleetPreviewMu.Unlock()
	})
	fleetPreviewMu.Lock()
	fleetPreviewEntries[token] = entry
	fleetPreviewMu.Unlock()

	return &FleetRestorePreviewResult{
		PreviewToken:     token,
		ArchiveId:        archive.Id,
		SourceTargetKey:  archive.TargetKey,
		SourceTargetName: archive.TargetName,
		TargetKey:        targetKey,
		TargetRole:       targetRole,
		TargetName:       targetName,
		CrossTarget:      targetKey != archive.TargetKey,
		Compatible:       compatible,
		Reason:           reason,
		CurrentDBType:    currentDBType,
		CurrentVersion:   currentVersion,
		Manifest:         *manifest,
		Tables:           manifest.Tables,
		ExpiresAt:        expires.Unix(),
	}, nil
}

// ConfirmRestore consumes a one-time previewToken, executes restore on the
// target server, and always writes a fleet_backup_logs audit entry.
func (s *FleetBackupService) ConfirmRestore(
	ctx context.Context,
	archiveID uint,
	previewToken string,
	actorID uint,
	actorName string,
	localFn LocalRestoreConfirmFunc,
) (*FleetRestoreConfirmResult, error) {
	token := strings.TrimSpace(previewToken)
	if token == "" {
		return nil, errors.New("previewToken is required")
	}
	fleetPreviewMu.Lock()
	entry, ok := fleetPreviewEntries[token]
	if !ok {
		fleetPreviewMu.Unlock()
		return nil, errors.New("invalid or expired previewToken")
	}
	if time.Now().After(entry.expiresAt) {
		delete(fleetPreviewEntries, token)
		if entry.timer != nil {
			entry.timer.Stop()
		}
		fleetPreviewMu.Unlock()
		return nil, errors.New("previewToken expired")
	}
	if entry.archiveID != archiveID || entry.actorID != actorID {
		fleetPreviewMu.Unlock()
		return nil, errors.New("previewToken does not match this archive or operator")
	}
	// Consume immediately so concurrent replays are rejected.
	delete(fleetPreviewEntries, token)
	if entry.timer != nil {
		entry.timer.Stop()
	}
	fleetPreviewMu.Unlock()

	started := time.Now()
	logRow := model.FleetBackupLog{
		RunId:      "rst_" + strconv.FormatInt(started.Unix(), 10) + "_" + fleetRandHex(4),
		Action:     model.FleetActionRestore,
		Trigger:    model.FleetTriggerManual,
		TargetKey:  entry.targetKey,
		TargetRole: entry.targetRole,
		TargetName: entry.targetName,
		NodeId:     entry.nodeID,
		BackupId:   archiveID,
		Status:     model.FleetStatusRunning,
		Actor:      actorName,
		StartedAt:  started.Unix(),
	}

	var (
		msg        string
		restoreErr error
	)
	if entry.isLocal {
		if localFn == nil {
			restoreErr = errors.New("local restore confirm handler is unavailable")
		} else {
			msg, restoreErr = localFn(entry.upstreamUploadID, actorID, actorName)
		}
	} else {
		var node model.ManagedNode
		if err := s.db().First(&node, entry.nodeID).Error; err != nil {
			restoreErr = err
		} else {
			msg, restoreErr = s.remoteRestoreConfirm(ctx, &node, entry.upstreamUploadID, actorName)
		}
	}

	if restoreErr != nil {
		res := s.finishLog(logRow, started, model.FleetStatusFailed, archiveID, 0, "restore failed", restoreErr.Error())
		return &FleetRestoreConfirmResult{
			LogId:      res.LogId,
			Status:     model.FleetStatusFailed,
			TargetKey:  entry.targetKey,
			TargetName: entry.targetName,
			Message:    restoreErr.Error(),
		}, restoreErr
	}
	if msg == "" {
		msg = "restore completed"
	}
	res := s.finishLog(logRow, started, model.FleetStatusSuccess, archiveID, 0, msg, "")
	return &FleetRestoreConfirmResult{
		LogId:      res.LogId,
		Status:     model.FleetStatusSuccess,
		TargetKey:  entry.targetKey,
		TargetName: entry.targetName,
		Message:    msg,
	}, nil
}

func (s *FleetBackupService) remoteRestorePreview(ctx context.Context, node *model.ManagedNode, archivePath, actor string) (uploadID string, manifest *database.BackupManifest, currentDBType, currentVersion string, compatible bool, reason string, err error) {
	client, baseURL, token, err := s.nodeHTTPClient(node, 2*time.Minute)
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	defer client.CloseIdleConnections()

	f, err := os.Open(archivePath)
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	defer f.Close()

	// Stream multipart body with field name "backup" (matches api/restore.go).
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, pErr := mw.CreateFormFile("backup", filepath.Base(archivePath))
		if pErr != nil {
			_ = pw.CloseWithError(pErr)
			return
		}
		if _, cErr := io.Copy(part, f); cErr != nil {
			_ = pw.CloseWithError(cErr)
			return
		}
		_ = pw.CloseWithError(mw.Close())
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/restorePreview", pr)
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-SUI-Proxy-Hop", "1")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if actor != "" {
		req.Header.Set("X-SUI-Hub-User", actor)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, "", "", false, "", fmt.Errorf("remote restorePreview HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var env apiMsgEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return "", nil, "", "", false, "", fmt.Errorf("invalid restorePreview response: %w", err)
	}
	if !env.Success {
		return "", nil, "", "", false, "", errors.New(env.Msg)
	}
	var parsed struct {
		UploadID       string                  `json:"uploadId"`
		Manifest       database.BackupManifest `json:"manifest"`
		CurrentDBType  string                  `json:"currentDbType"`
		CurrentVersion string                  `json:"currentVersion"`
		Compatible     bool                    `json:"compatible"`
		Reason         string                  `json:"reason"`
	}
	if err := json.Unmarshal(env.Obj, &parsed); err != nil {
		return "", nil, "", "", false, "", err
	}
	return parsed.UploadID, &parsed.Manifest, parsed.CurrentDBType, parsed.CurrentVersion, parsed.Compatible, parsed.Reason, nil
}

func (s *FleetBackupService) remoteRestoreConfirm(ctx context.Context, node *model.ManagedNode, uploadID, actor string) (string, error) {
	client, baseURL, token, err := s.nodeHTTPClient(node, 3*time.Minute)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()

	payload, _ := json.Marshal(map[string]any{
		"uploadId":          uploadID,
		"confirmOverwrite":  true,
		"confirmDisconnect": true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/restoreConfirm", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-SUI-Proxy-Hop", "1")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if actor != "" {
		req.Header.Set("X-SUI-Hub-User", actor)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("remote restoreConfirm HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var env apiMsgEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return "", fmt.Errorf("invalid restoreConfirm response: %w", err)
	}
	if !env.Success {
		return "", errors.New(env.Msg)
	}
	return env.Msg, nil
}
