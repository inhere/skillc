package installapp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/inhere/skillc/internal/app/apputil"
	"github.com/inhere/skillc/internal/app/searchapp"
	"github.com/inhere/skillc/internal/domain/agent"
	cfg "github.com/inhere/skillc/internal/domain/config"
	installpkg "github.com/inhere/skillc/internal/domain/install"
	lockpkg "github.com/inhere/skillc/internal/domain/lock"
	"github.com/inhere/skillc/internal/domain/skill"
	"github.com/inhere/skillc/internal/infra/agentfs"
	"github.com/inhere/skillc/internal/infra/filelock"
	"github.com/inhere/skillc/internal/infra/fsx"
	"github.com/inhere/skillc/internal/infra/hashx"
	"github.com/inhere/skillc/internal/infra/lockstore"
	"github.com/inhere/skillc/internal/infra/repoindex"
)

// MergeResult 是一次按文件合并的结果。
type MergeResult = installpkg.MergeResult

type skillLookup interface {
	Resolve(target string) ([]skill.Skill, error)
}

type RestoreResolver func(record lockpkg.Record) (skill.Skill, bool, error)

type RuntimeRecord struct {
	lockpkg.Record
	Agent         string
	Scope         string
	InstalledPath string
	// BackupPath 是覆盖安装目录前生成的备份路径，未备份时为空。
	BackupPath string `json:"backup_path,omitempty"`
}

type CommandResult struct {
	Installed     []RuntimeRecord
	Restored      []RuntimeRecord
	Skipped       []InstallItemError
	ResolveFailed []searchapp.TargetError
	InstallFailed []InstallItemError
}

type InstallItemError struct {
	SkillID string
	Reason  string
}

type BatchInstallResult struct {
	Installed []RuntimeRecord
	Failed    []InstallItemError
}

type UninstallReq struct {
	Skills  []string
	Agent   string
	Scope   string
	WorkDir string
	// Force 为 true 时删除含本地改动的安装目录。
	Force bool
}

type UninstallPlan struct {
	Agent string              `json:"agent"`
	Scope string              `json:"scope"`
	Items []UninstallPlanItem `json:"items"`
}

type UninstallPlanItem struct {
	Action              string `json:"action"`
	SkillID             string `json:"skill_id"`
	QualifiedName       string `json:"qualified_name,omitempty"`
	SourceQualifiedName string `json:"source_qualified_name,omitempty"`
	SourceID            string `json:"source_id,omitempty"`
	Version             string `json:"version,omitempty"`
	Agent               string `json:"agent"`
	Scope               string `json:"scope"`
	InstalledPath       string `json:"installed_path,omitempty"`
	Reason              string `json:"reason,omitempty"`
	// LocalChanges 表示安装目录内容与部署指纹不一致，直接删除会丢失本地改动。
	LocalChanges bool `json:"local_changes,omitempty"`
}

type UninstallResult struct {
	Plan    UninstallPlan       `json:"plan"`
	Removed []UninstallPlanItem `json:"removed"`
	Failed  []InstallItemError  `json:"failed,omitempty"`
}

type Service struct {
	lockFile          string
	store             *lockstore.Store
	installer         *agentfs.Installer
	now               func() time.Time
	config            cfg.Config
	workDir           string
	installerExplicit bool
	fallbackNotifier  agentfs.FallbackNotifier
	restoreResolver   RestoreResolver
	force             bool
}

func (s *Service) WithForce(force bool) *Service {
	clone := *s
	clone.force = force
	return &clone
}

func NewService(lockFile string) *Service {
	return &Service{
		lockFile:  lockFile,
		store:     lockstore.NewStore(),
		installer: agentfs.NewInstaller(),
		now:       time.Now,
	}
}

func (s *Service) WithRuntime(config cfg.Config, workDir string) *Service {
	clone := *s
	clone.config = config
	clone.workDir = workDir
	runtime := clone.runtimeConfig()
	clone.store = clone.store.WithAgentResolver(runtime.CanonicalAgentName)
	if !clone.installerExplicit {
		mode := agentfs.NormalizeMode(strings.TrimSpace(config.InstallMode))
		installer := agentfs.NewInstallerWithMode(mode)
		installer.OnSymlinkFallback = clone.fallbackNotifier
		clone.installer = installer
	}
	return &clone
}

// WithInstallMode 返回一个使用指定安装模式的 Service 副本。
// 用于 CLI 的 --copy / --install-mode 标志覆盖 config.InstallMode。
// 该设置在后续 WithRuntime 中不会被 config 覆盖。
func (s *Service) WithInstallMode(mode agentfs.Mode) *Service {
	clone := *s
	installer := agentfs.NewInstallerWithMode(mode)
	installer.OnSymlinkFallback = clone.fallbackNotifier
	clone.installer = installer
	clone.installerExplicit = true
	return &clone
}

// WithSymlinkFallbackNotifier 注入 symlink 失败回退到 copy 时的回调（用于打印提示）
func (s *Service) WithSymlinkFallbackNotifier(notifier agentfs.FallbackNotifier) *Service {
	clone := *s
	clone.fallbackNotifier = notifier
	if clone.installer == nil {
		clone.installer = agentfs.NewInstaller()
	}
	cloneInstaller := *clone.installer
	cloneInstaller.OnSymlinkFallback = notifier
	clone.installer = &cloneInstaller
	return &clone
}

func (s *Service) WithRestoreResolver(resolver RestoreResolver) *Service {
	clone := *s
	clone.restoreResolver = resolver
	return &clone
}

type InstallReq struct {
	SkillID string
	Agent   string
	Scope   string
	WorkDir string
	Profile string
}

// Run installs skills. 通过 skill id 搜索并安装技能
func (s *Service) Run(config cfg.Config, req InstallReq, lookup skillLookup) (CommandResult, error) {
	runtimeSvc := s.WithRuntime(config, req.WorkDir)
	if req.SkillID == "" {
		restored, skipped, err := runtimeSvc.Restore(sourcePathMap(config))
		if err != nil {
			return CommandResult{}, err
		}
		return CommandResult{Restored: restored, Skipped: skipped}, nil
	}

	if lookup == nil {
		return CommandResult{}, fmt.Errorf("skill lookup is required")
	}

	items, err := lookup.Resolve(req.SkillID)
	if err != nil {
		return CommandResult{}, err
	}
	return runtimeSvc.RunResolved(config, req, items, nil)
}

func (s *Service) RunResolved(config cfg.Config, req InstallReq, items []skill.Skill, resolveFailed []searchapp.TargetError) (CommandResult, error) {
	runtimeSvc := s.WithRuntime(config, req.WorkDir)
	scope, err := parseScope(req.Scope)
	if err != nil {
		return CommandResult{}, err
	}
	scopeKey, err := resolveScopeKey(scope, req.WorkDir)
	if err != nil {
		return CommandResult{}, err
	}
	targetRoot, err := agent.ResolveInstallPath(config, req.WorkDir, req.Agent, scope)
	if err != nil {
		return CommandResult{}, err
	}

	installResult, err := runtimeSvc.InstallMulti(items, req.Agent, scope, scopeKey, targetRoot, req.Profile)
	if err != nil {
		return CommandResult{}, err
	}
	return CommandResult{
		Installed:     installResult.Installed,
		ResolveFailed: resolveFailed,
		InstallFailed: installResult.Failed,
	}, nil
}

// InstallMulti installs multiple skills with a single lock file load/save.
func (s *Service) InstallMulti(items []skill.Skill, agentName string, scope agent.Scope, scopeKey string, targetRoot string, profileName string) (BatchInstallResult, error) {
	unlock, err := s.lockState()
	if err != nil {
		return BatchInstallResult{}, err
	}
	defer unlock()
	result := BatchInstallResult{
		Installed: make([]RuntimeRecord, 0, len(items)),
		Failed:    make([]InstallItemError, 0),
	}

	locks, err := s.loadLockFile()
	if err != nil {
		return result, err
	}

	for _, item := range items {
		record, err := s.installInto(item, agentName, scope, scopeKey, targetRoot, locks, profileName)
		if err != nil {
			result.Failed = append(result.Failed, InstallItemError{SkillID: item.ID, Reason: err.Error()})
			continue
		}
		result.Installed = append(result.Installed, record)
	}

	if len(result.Installed) > 0 {
		if err := s.store.Save(s.lockFile, locks); err != nil {
			return result, err
		}
	}
	return result, nil
}

// Install installs a single skill.
func (s *Service) Install(item skill.Skill, agentName string, scope agent.Scope, scopeKey string, targetRoot string) (RuntimeRecord, error) {
	unlock, err := s.lockState()
	if err != nil {
		return RuntimeRecord{}, err
	}
	defer unlock()
	locks, err := s.loadLockFile()
	if err != nil {
		return RuntimeRecord{}, err
	}
	record, err := s.installInto(item, agentName, scope, scopeKey, targetRoot, locks, "")
	if err != nil {
		return RuntimeRecord{}, err
	}
	if err := s.store.Save(s.lockFile, locks); err != nil {
		return RuntimeRecord{}, err
	}
	return record, nil
}

// installInto installs a skill into the provided locks map without saving.
func (s *Service) installInto(item skill.Skill, agentName string, scope agent.Scope, scopeKey string, targetRoot string, locks lockpkg.File, profileName string) (RuntimeRecord, error) {
	agentName = s.canonicalAgent(agentName)
	records := append([]lockpkg.Record(nil), locks[scopeKey]...)
	now := s.now()
	record := newLockRecord(item, agentName, profileName, now)
	conflict, hasConflict := findConflictingSkillSource(records, record)
	if hasConflict && !s.force {
		return RuntimeRecord{}, fmt.Errorf("skill already installed from another source: %s (%s)", item.ID, conflict.SourceQualifiedName)
	}

	targetPath, err := installTargetPath(item, targetRoot)
	if err != nil {
		return RuntimeRecord{}, err
	}
	backupPath, err := s.guardOverwrite(findInstalledRecord(records, record), scopeKey, targetPath)
	if err != nil {
		return RuntimeRecord{}, err
	}
	sourceDir, err := skillSourceDir(item)
	if err != nil {
		return RuntimeRecord{}, err
	}
	if err := s.installer.Install(sourceDir, targetPath); err != nil {
		return RuntimeRecord{}, err
	}
	if err := s.stampDeployed(&record, targetPath); err != nil {
		return RuntimeRecord{}, err
	}

	if hasConflict {
		records = removeConflictingAgent(records, record)
	}
	records, record = upsertRecord(records, record)
	if len(records) == 0 {
		delete(locks, scopeKey)
	} else {
		locks[scopeKey] = records
	}
	runtime := newRuntimeRecord(record, agentName, scope, targetPath)
	runtime.BackupPath = backupPath
	return runtime, nil
}

func (s *Service) ReinstallAtPath(item skill.Skill, agentName string, scope agent.Scope, scopeKey string, targetPath string) (RuntimeRecord, error) {
	agentName = s.canonicalAgent(agentName)
	unlock, err := s.lockState()
	if err != nil {
		return RuntimeRecord{}, err
	}
	defer unlock()
	locks, err := s.loadLockFile()
	if err != nil {
		return RuntimeRecord{}, err
	}

	records := append([]lockpkg.Record(nil), locks[scopeKey]...)
	next := newLockRecord(item, agentName, "", s.now())
	backupPath, err := s.guardOverwrite(findInstalledRecord(records, next), scopeKey, targetPath)
	if err != nil {
		return RuntimeRecord{}, err
	}
	sourceDir, err := skillSourceDir(item)
	if err != nil {
		return RuntimeRecord{}, err
	}
	if err := s.installer.Install(sourceDir, targetPath); err != nil {
		return RuntimeRecord{}, err
	}

	now := s.now()
	record := newLockRecord(item, agentName, "", now)
	if err := s.stampDeployed(&record, targetPath); err != nil {
		return RuntimeRecord{}, err
	}

	records, record = upsertRecord(records, record)
	if len(records) == 0 {
		delete(locks, scopeKey)
	} else {
		locks[scopeKey] = records
	}
	if err := s.store.Save(s.lockFile, locks); err != nil {
		return RuntimeRecord{}, err
	}
	runtime := newRuntimeRecord(record, agentName, scope, targetPath)
	runtime.BackupPath = backupPath
	return runtime, nil
}

// UninstallMulti uninstalls multiple skills.
func (s *Service) UninstallMulti(skillIDs []string, agentName string, scope agent.Scope) ([]string, error) {
	removed := make([]string, 0, len(skillIDs))
	var errs []error
	for _, skillID := range skillIDs {
		if err := s.Uninstall(skillID, agentName, scope); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", skillID, err))
			continue
		}
		removed = append(removed, skillID)
	}
	return removed, errors.Join(errs...)
}

func (s *Service) PlanUninstall(req UninstallReq) (UninstallPlan, error) {
	scope, err := parseScope(req.Scope)
	if err != nil {
		return UninstallPlan{}, err
	}
	agentName := strings.TrimSpace(req.Agent)
	if agentName == "" {
		agentName = agent.DefaultAgentName
	}
	agentName = s.canonicalAgent(agentName)
	runtimeSvc := s.WithRuntime(s.runtimeConfig(), firstNonEmpty(req.WorkDir, s.runtimeWorkDir()))
	locks, err := runtimeSvc.loadLockFile()
	if err != nil {
		return UninstallPlan{}, err
	}

	plan := UninstallPlan{Agent: agentName, Scope: string(scope)}
	for _, target := range req.Skills {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		found := false
		for _, scopeKey := range runtimeSvc.matchScopeKeys(locks, scope) {
			for _, record := range locks[scopeKey] {
				if !matchesSkillTarget(record, target) || !containsAgent(record.Agents, agentName) {
					continue
				}
				path, err := runtimeSvc.resolveInstalledPath(scopeKey, scope, agentName, record)
				if err != nil {
					return UninstallPlan{}, err
				}
				action := "remove_agent"
				if len(record.Agents) == 1 {
					action = "remove_record"
				}
				drift, err := installpkg.DetectDrift(record, path)
				if err != nil {
					return UninstallPlan{}, err
				}
				plan.Items = append(plan.Items, UninstallPlanItem{
					Action:              action,
					SkillID:             record.SkillID,
					QualifiedName:       record.QualifiedName,
					SourceQualifiedName: record.SourceQualifiedName,
					SourceID:            record.SourceID,
					Version:             record.Version,
					Agent:               agentName,
					Scope:               string(scope),
					InstalledPath:       path,
					LocalChanges:        drift.Tracked && drift.Modified,
				})
				found = true
			}
		}
		if !found {
			plan.Items = append(plan.Items, UninstallPlanItem{
				Action:  "error",
				SkillID: target,
				Agent:   agentName,
				Scope:   string(scope),
				Reason:  "skill not found",
			})
		}
	}
	return plan, nil
}

func (s *Service) RunUninstall(req UninstallReq) (UninstallResult, error) {
	plan, err := s.PlanUninstall(req)
	if err != nil {
		return UninstallResult{}, err
	}
	result := UninstallResult{Plan: plan}
	for _, item := range plan.Items {
		if item.Action == "error" {
			result.Failed = append(result.Failed, InstallItemError{SkillID: item.SkillID, Reason: item.Reason})
		}
	}
	if len(result.Failed) > 0 {
		return result, fmt.Errorf("uninstall plan has errors")
	}
	scope, err := parseScope(req.Scope)
	if err != nil {
		return result, err
	}
	runtimeSvc := s.WithRuntime(s.runtimeConfig(), firstNonEmpty(req.WorkDir, s.runtimeWorkDir())).WithForce(req.Force)
	if _, err := runtimeSvc.UninstallMulti(req.Skills, plan.Agent, scope); err != nil {
		return result, err
	}
	result.Removed = append(result.Removed, plan.Items...)
	return result, nil
}

func (s *Service) Uninstall(skillID string, agentName string, scope agent.Scope) error {
	agentName = s.canonicalAgent(agentName)
	unlock, err := s.lockState()
	if err != nil {
		return err
	}
	defer unlock()
	locks, err := s.loadLockFile()
	if err != nil {
		return err
	}
	if len(locks) == 0 {
		return fmt.Errorf("skill not found: %s", skillID)
	}

	scopeKeys := s.matchScopeKeys(locks, scope)
	updated := false
	for _, scopeKey := range scopeKeys {
		records := locks[scopeKey]
		nextRecords := make([]lockpkg.Record, 0, len(records))
		for _, record := range records {
			if !matchesSkillTarget(record, skillID) {
				nextRecords = append(nextRecords, record)
				continue
			}
			if !containsAgent(record.Agents, agentName) {
				nextRecords = append(nextRecords, record)
				continue
			}

			targetPath, err := s.resolveInstalledPath(scopeKey, scope, agentName, record)
			if err != nil {
				return err
			}
			if err := s.guardUninstall(record, targetPath); err != nil {
				return err
			}
			if err := s.installer.Remove(targetPath); err != nil {
				return err
			}

			updated = true
			record.Agents = removeAgent(record.Agents, agentName)
			if len(record.Agents) == 0 {
				continue
			}
			record.UpdatedAt = s.now()
			nextRecords = append(nextRecords, record)
		}
		if len(nextRecords) == 0 {
			delete(locks, scopeKey)
			continue
		}
		locks[scopeKey] = nextRecords
	}
	if !updated {
		return fmt.Errorf("skill not found: %s", skillID)
	}
	return s.store.Save(s.lockFile, locks)
}

// Restore 按 lock 记录重新安装所有技能。
// 存在本地改动的目录会被跳过并返回，避免 restore 覆盖未提交的调整。
func (s *Service) Restore(sourcePaths map[string]string) ([]RuntimeRecord, []InstallItemError, error) {
	unlock, err := s.lockState()
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	locks, err := s.loadLockFile()
	if err != nil {
		return nil, nil, err
	}
	if len(locks) == 0 {
		return []RuntimeRecord{}, nil, nil
	}

	scopeKeys := make([]string, 0, len(locks))
	for scopeKey := range locks {
		scopeKeys = append(scopeKeys, scopeKey)
	}
	sort.Strings(scopeKeys)

	restored := make([]RuntimeRecord, 0)
	skipped := make([]InstallItemError, 0)
	indexed := s.indexedSkills()
	for _, scopeKey := range scopeKeys {
		scope := scopeFromKey(scopeKey)
		for recordIndex := range locks[scopeKey] {
			record := &locks[scopeKey][recordIndex]
			sourcePath, err := s.restoreSourcePath(*record, sourcePaths, indexed)
			if err != nil {
				return nil, nil, err
			}
			for _, agentName := range record.Agents {
				targetPath, err := s.resolveInstalledPath(scopeKey, scope, agentName, *record)
				if err != nil {
					return nil, nil, err
				}
				backupPath, err := s.guardOverwrite(*record, scopeKey, targetPath)
				if err != nil {
					if errors.Is(err, apputil.ErrLocalChanges) {
						skipped = append(skipped, InstallItemError{SkillID: record.SkillID, Reason: err.Error()})
						continue
					}
					return nil, nil, err
				}
				if err := s.installer.Install(sourcePath, targetPath); err != nil {
					return nil, nil, err
				}
				if err := s.stampDeployed(record, targetPath); err != nil {
					return nil, nil, err
				}
				runtime := newRuntimeRecord(*record, agentName, scope, targetPath)
				runtime.BackupPath = backupPath
				restored = append(restored, runtime)
			}
		}
	}
	if len(restored) > 0 {
		if err := s.store.Save(s.lockFile, locks); err != nil {
			return nil, nil, err
		}
	}
	return restored, skipped, nil
}

func (s *Service) restoreSourcePath(record lockpkg.Record, sourcePaths map[string]string, indexed []skill.Skill) (string, error) {
	if s.restoreResolver != nil {
		if item, handled, err := s.restoreResolver(record); err != nil {
			return "", err
		} else if handled {
			return skillSourceDir(item)
		}
	}
	// 优先按索引里的 skill 目录恢复：sourcePaths 存的是 source 根目录，
	// 直接使用根目录会把整个 source 复制进单个安装目录。
	for _, item := range indexed {
		if item.Path != "" && installpkg.SameIdentity(record, item) {
			return skillSourceDir(item)
		}
	}
	sourceRoot, ok := sourcePaths[record.SourceID]
	if !ok {
		return "", fmt.Errorf("source path not found for %s", record.SourceID)
	}
	entry := strings.TrimSpace(record.InstallEntry)
	if entry == "" || entry == "." {
		// 索引不可用时按 skill id 再定位一层，避免把 source 根目录当成 skill 目录
		if nested, err := fsx.SafeJoin(sourceRoot, record.SkillID); err == nil && isDir(nested) {
			return nested, nil
		}
		return sourceRoot, nil
	}
	return fsx.SafeJoin(sourceRoot, entry)
}

// indexedSkills 读取索引中的 skill 列表，用于 restore 精确定位 skill 目录。
func (s *Service) indexedSkills() []skill.Skill {
	items, err := repoindex.NewStore().Load(s.runtimeConfig().IndexFile)
	if err != nil {
		return nil
	}
	return items
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func (s *Service) loadLockFile() (lockpkg.File, error) {
	locks, err := s.store.Load(s.lockFile)
	if err == nil {
		if locks == nil {
			return lockpkg.File{}, nil
		}
		return locks, nil
	}
	if os.IsNotExist(err) {
		return lockpkg.File{}, nil
	}
	return nil, err
}

func (s *Service) lockState() (func(), error) {
	l := filelock.New(s.lockFile + ".lck")
	if err := l.Lock(); err != nil {
		return nil, err
	}
	return func() { _ = l.Unlock() }, nil
}

func (s *Service) matchScopeKeys(locks lockpkg.File, scope agent.Scope) []string {
	if scope == agent.ScopeUser {
		if _, ok := locks[lockpkg.GlobalKey]; ok {
			return []string{lockpkg.GlobalKey}
		}
		return nil
	}
	workDir := s.runtimeWorkDir()
	if workDir == "" {
		return nil
	}
	scopeKey, err := resolveScopeKey(scope, workDir)
	if err != nil {
		return nil
	}
	if _, ok := locks[scopeKey]; !ok {
		return nil
	}
	return []string{scopeKey}
}

func (s *Service) resolveInstalledPath(scopeKey string, scope agent.Scope, agentName string, record lockpkg.Record) (string, error) {
	baseDir := s.runtimeWorkDir()
	if scope == agent.ScopeProject {
		baseDir = scopeKey
	}
	targetRoot, err := agent.ResolveInstallPath(s.runtimeConfig(), baseDir, agentName, scope)
	if err != nil {
		return "", err
	}
	return filepath.Join(targetRoot, record.SkillID), nil
}

func (s *Service) runtimeConfig() cfg.Config {
	if len(s.config.AgentTools) != 0 {
		return s.config
	}
	return cfg.DefaultConfig()
}

func (s *Service) runtimeWorkDir() string {
	if strings.TrimSpace(s.workDir) != "" {
		return s.workDir
	}
	cwd, err := os.Getwd()
	if err == nil && strings.TrimSpace(cwd) != "" {
		return cwd
	}
	return filepath.Dir(s.lockFile)
}

func newRuntimeRecord(record lockpkg.Record, agentName string, scope agent.Scope, targetPath string) RuntimeRecord {
	return RuntimeRecord{
		Record:        record,
		Agent:         agentName,
		Scope:         string(scope),
		InstalledPath: targetPath,
	}
}

func newLockRecord(item skill.Skill, agentName string, profileName string, now time.Time) lockpkg.Record {
	return lockpkg.Record{
		SkillID:             item.ID,
		QualifiedName:       item.QualifiedName,
		SourceQualifiedName: item.SourceQualifiedName,
		Version:             item.Version,
		SourceID:            item.SourceID,
		SourceType:          string(item.SourceType),
		SourceResolvedRef:   item.SourceResolvedRef,
		Profile:             profileName,
		InstallEntry:        item.InstallEntry,
		Agents:              []string{agentName},
		Checksum:            item.Checksum,
		RegistryEntryID:     item.RegistryEntryID,
		RegistryURL:         item.RegistryURL,
		DownloadURL:         item.DownloadURL,
		SourceURL:           item.SourceURL,
		SourceRef:           item.SourceRef,
		InstalledAt:         now,
		UpdatedAt:           now,
	}
}

func upsertRecord(records []lockpkg.Record, next lockpkg.Record) ([]lockpkg.Record, lockpkg.Record) {
	for i, record := range records {
		if sameInstallIdentity(record, next) {
			next.InstalledAt = record.InstalledAt
			next.Agents = mergeAgents(record.Agents, next.Agents)
			if next.Profile == "" {
				next.Profile = record.Profile
			}
			records[i] = next
			return records, next
		}
	}
	next.Agents = mergeAgents(nil, next.Agents)
	return append(records, next), next
}

func sameInstallIdentity(current lockpkg.Record, next lockpkg.Record) bool {
	return installpkg.SameIdentity(current, skill.Skill{ID: next.SkillID, SourceID: next.SourceID, SourceQualifiedName: next.SourceQualifiedName, QualifiedName: next.QualifiedName})
}

func installTargetPath(item skill.Skill, targetRoot string) (string, error) {
	return fsx.SafeJoin(targetRoot, item.ID)
}

// skillSourceDir 计算 skill 在来源仓库/缓存里的内容目录。
// install_entry 来自第三方 SKILL.md 的前 matter，必须当作相对路径校验，不能直接拼进文件系统。
func skillSourceDir(item skill.Skill) (string, error) {
	entry := strings.TrimSpace(item.InstallEntry)
	if entry == "" || entry == "." {
		return item.Path, nil
	}
	return fsx.SafeJoin(item.Path, entry)
}

// MergeAtPath 按文件三方合并源内容到目标目录。
//
// baseline 取记录里的 installed_files：本地未改的文件跟随上游，本地改过的文件保留，
// 双方都改过的文件默认保留本地并把上游内容写成 <path>.incoming；force 为 true 时改为
// 取上游内容，并在合并前整目录备份。没有文件清单（旧记录或 link 安装）时退回整体覆盖语义。
func (s *Service) MergeAtPath(item skill.Skill, agentName string, scope agent.Scope, scopeKey string, targetPath string, force bool) (RuntimeRecord, MergeResult, error) {
	agentName = s.canonicalAgent(agentName)
	unlock, err := s.lockState()
	if err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}
	defer unlock()
	locks, err := s.loadLockFile()
	if err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}

	records := append([]lockpkg.Record(nil), locks[scopeKey]...)
	previous := findInstalledRecord(records, newLockRecord(item, agentName, "", s.now()))
	sourceDir, err := skillSourceDir(item)
	if err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}

	if len(previous.InstalledFiles) == 0 {
		// 缺少文件清单：退回整体覆盖（必要时先备份）
		backupPath, err := s.guardOverwrite(previous, scopeKey, targetPath)
		if err != nil {
			return RuntimeRecord{}, MergeResult{}, err
		}
		if err := s.installer.Install(sourceDir, targetPath); err != nil {
			return RuntimeRecord{}, MergeResult{}, err
		}
		record := newLockRecord(item, agentName, "", s.now())
		if err := s.stampDeployed(&record, targetPath); err != nil {
			return RuntimeRecord{}, MergeResult{}, err
		}
		records, record = upsertRecord(records, record)
		if err := s.saveScopeRecords(locks, scopeKey, records); err != nil {
			return RuntimeRecord{}, MergeResult{}, err
		}
		runtime := newRuntimeRecord(record, agentName, scope, targetPath)
		runtime.BackupPath = backupPath
		return runtime, MergeResult{}, nil
	}

	incoming, err := hashx.Deployed(sourceDir)
	if err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}
	current, err := hashx.Deployed(targetPath)
	if err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}
	plan := installpkg.PlanMerge(previous.InstalledFiles, current.Files, incoming.Files)
	result := installpkg.Summarize(plan)

	var backupPath string
	if force && len(result.Conflicts) > 0 {
		// 冲突按上游覆盖前先整目录备份
		backupPath, err = apputil.OverwriteGuard{BackupRoot: s.runtimeConfig().BackupDir, Force: true}.
			Backup(scopeKey, item.ID, targetPath)
		if err != nil {
			return RuntimeRecord{}, MergeResult{}, err
		}
		result.Updated = append(result.Updated, result.Conflicts...)
		result.Conflicts = nil
	}
	if err := applyMerge(plan, sourceDir, targetPath, force); err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}

	record := newLockRecord(item, agentName, "", s.now())
	record.InstallMode = string(agentfs.ModeCopy)
	// 基线记录源内容：被保留的本地改动在下次合并时仍然算 modified
	record.InstalledChecksum = incoming.Sum
	record.InstalledFiles = incoming.Files
	records, record = upsertRecord(records, record)
	if err := s.saveScopeRecords(locks, scopeKey, records); err != nil {
		return RuntimeRecord{}, MergeResult{}, err
	}
	runtime := newRuntimeRecord(record, agentName, scope, targetPath)
	runtime.BackupPath = backupPath
	return runtime, result, nil
}

// saveScopeRecords 写回单个 scope 的记录并保存 lock 文件。
func (s *Service) saveScopeRecords(locks lockpkg.File, scopeKey string, records []lockpkg.Record) error {
	if len(records) == 0 {
		delete(locks, scopeKey)
	} else {
		locks[scopeKey] = records
	}
	return s.store.Save(s.lockFile, locks)
}

// applyMerge 执行合并计划：写上游内容、删除跟随上游删除的文件，
// 冲突文件默认保留本地并写入 <path>.incoming，force 时改为取上游内容。
func applyMerge(plan []installpkg.MergeItem, sourceDir string, targetDir string, force bool) error {
	for _, item := range plan {
		switch item.Action {
		case installpkg.MergeTakeIncoming, installpkg.MergeAddIncoming:
			if err := copyMergeFile(sourceDir, targetDir, item.Path, item.Path); err != nil {
				return err
			}
		case installpkg.MergeRemove:
			target, err := fsx.SafeJoin(targetDir, item.Path)
			if err != nil {
				return err
			}
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
		case installpkg.MergeConflict:
			if force {
				if err := copyMergeFile(sourceDir, targetDir, item.Path, item.Path); err != nil {
					return err
				}
				continue
			}
			// 保留本地内容，把上游版本写到旁边供人工合并
			if err := copyMergeFile(sourceDir, targetDir, item.Path, item.Path+".incoming"); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyMergeFile 把 sourceDir 下的文件复制到 targetDir 下的目标路径。
func copyMergeFile(sourceDir string, targetDir string, sourceRel string, targetRel string) error {
	sourcePath, err := fsx.SafeJoin(sourceDir, sourceRel)
	if err != nil {
		return err
	}
	targetPath, err := fsx.SafeJoin(targetDir, targetRel)
	if err != nil {
		return err
	}
	return fsx.CopyFile(sourcePath, targetPath)
}

// canonicalAgent 把 agent 名称/别名统一为正式名称，保证 lock 记录和匹配都使用正式名。
func (s *Service) canonicalAgent(name string) string {
	runtime := s.runtimeConfig()
	return runtime.CanonicalAgentName(name)
}

// findInstalledRecord 找出同一技能、同一来源的已安装记录，用于读取部署指纹。
func findInstalledRecord(records []lockpkg.Record, next lockpkg.Record) lockpkg.Record {
	for _, record := range records {
		if sameInstallIdentity(record, next) {
			return record
		}
	}
	return lockpkg.Record{}
}

// guardOverwrite 在覆盖已存在的安装目录前保护本地改动，需要时先备份旧目录。
// 返回备份路径（未备份时为空）。
func (s *Service) guardOverwrite(record lockpkg.Record, scopeKey string, targetPath string) (string, error) {
	guard := apputil.OverwriteGuard{
		BackupRoot: s.runtimeConfig().BackupDir,
		Force:      s.force,
	}
	return guard.GuardOverwrite(record, scopeKey, targetPath)
}

// guardUninstall 在删除已安装目录前保护本地改动。
func (s *Service) guardUninstall(record lockpkg.Record, targetPath string) error {
	if s.force {
		return nil
	}
	drift, err := installpkg.DetectDrift(record, targetPath)
	if err != nil {
		return err
	}
	if drift.Tracked && drift.Modified {
		return fmt.Errorf("%w: %s (rerun with --force to remove)", apputil.ErrLocalChanges, targetPath)
	}
	return nil
}

// stampDeployed 记录安装后的目标目录指纹、逐文件哈希与生效的安装方式。
// 只有 copy 模式的目标目录是独立内容，link 模式（symlink/junction）下目标目录就是源目录。
func (s *Service) stampDeployed(record *lockpkg.Record, targetPath string) error {
	record.InstallMode = string(s.installer.Mode)
	if s.installer.Mode != agentfs.ModeCopy {
		record.InstalledChecksum = ""
		record.InstalledFiles = nil
		return nil
	}
	return s.stampBaseline(record, targetPath)
}

// stampBaseline 把目录内容记为部署基线（指纹 + 逐文件哈希）。
// 合并时基线取源内容，因此本地保留的改动会继续被识别为 modified。
func (s *Service) stampBaseline(record *lockpkg.Record, dir string) error {
	info, err := hashx.Deployed(dir)
	if err != nil {
		return err
	}
	record.InstalledChecksum = info.Sum
	record.InstalledFiles = info.Files
	return nil
}

func findConflictingSkillSource(records []lockpkg.Record, next lockpkg.Record) (lockpkg.Record, bool) {
	for _, record := range records {
		if record.SkillID != next.SkillID || !containsAgent(record.Agents, next.Agents[0]) {
			continue
		}
		if sameInstallIdentity(record, next) {
			return lockpkg.Record{}, false
		}
		return record, true
	}
	return lockpkg.Record{}, false
}

func removeConflictingAgent(records []lockpkg.Record, next lockpkg.Record) []lockpkg.Record {
	result := make([]lockpkg.Record, 0, len(records))
	for _, record := range records {
		if record.SkillID == next.SkillID && !sameInstallIdentity(record, next) {
			record.Agents = removeAgent(record.Agents, next.Agents[0])
			if len(record.Agents) == 0 {
				continue
			}
		}
		result = append(result, record)
	}
	return result
}

func sourcePathMap(config cfg.Config) map[string]string {
	paths := make(map[string]string, len(config.Sources))
	for _, src := range config.Sources {
		if src.Path == "" {
			continue
		}
		paths[src.ID] = src.Path
	}
	return paths
}

func parseScope(value string) (agent.Scope, error) {
	return apputil.ParseScope(value)
}

func resolveScopeKey(scope agent.Scope, workDir string) (string, error) {
	return apputil.ResolveScopeKey(scope, workDir)
}

func scopeFromKey(scopeKey string) agent.Scope {
	return apputil.ScopeFromKey(scopeKey)
}

func matchesSkillTarget(record lockpkg.Record, target string) bool {
	return record.SkillID == target || record.QualifiedName == target || record.SourceQualifiedName == target
}

func containsAgent(agents []string, agentName string) bool {
	for _, current := range agents {
		if current == agentName {
			return true
		}
	}
	return false
}

func removeAgent(agents []string, agentName string) []string {
	next := make([]string, 0, len(agents))
	for _, current := range agents {
		if current == agentName {
			continue
		}
		next = append(next, current)
	}
	return next
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func mergeAgents(existing []string, incoming []string) []string {
	set := make(map[string]struct{}, len(existing)+len(incoming))
	merged := make([]string, 0, len(existing)+len(incoming))
	for _, agentName := range append(append([]string(nil), existing...), incoming...) {
		if agentName == "" {
			continue
		}
		if _, ok := set[agentName]; ok {
			continue
		}
		set[agentName] = struct{}{}
		merged = append(merged, agentName)
	}
	sort.Strings(merged)
	return merged
}
