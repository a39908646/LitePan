package file

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"time"

	"litepan/internal/cache"
	"litepan/internal/core/driverexec"
	"litepan/internal/domain"
	"litepan/internal/driver"
	"litepan/internal/eventbus"
	"litepan/internal/settings"
)

// defaultDirTTL 是 settings 不可用（如测试）时的目录缓存兜底时长。
const defaultDirTTL = 30 * time.Minute

const (
	maxResolvedPathBytes = 4096
	maxResolvedPathDepth = 64
)

// Service 跨驱动文件浏览；读走缓存，写后发 FileMutated。
type Service struct {
	exec     *driverexec.Executor
	cache    *cache.Service
	accounts domain.AccountRepository
	bus      *eventbus.Bus
	settings *settings.Service
	listHits *cache.HitTracker
	log      *slog.Logger
}

func NewService(exec *driverexec.Executor, c *cache.Service, accounts domain.AccountRepository, bus *eventbus.Bus, set *settings.Service, listHits *cache.HitTracker) *Service {
	return &Service{exec: exec, cache: c, accounts: accounts, bus: bus, settings: set, listHits: listHits, log: slog.Default()}
}

// SetLogger 装配期注入 file_op 模块 logger；不调用则回落 slog.Default。
func (s *Service) SetLogger(log *slog.Logger) {
	if log != nil {
		s.log = log
	}
}

// InvalidateDirectoryCaches 清除指定账号的全部目录列表缓存。
func (s *Service) InvalidateDirectoryCaches(accountID int64) {
	if s == nil {
		return
	}
	cache.InvalidateAccountDirKeys(s.cache, accountID)
}

// List 列举某账号下 parentID 目录的子项。forceRefresh 时跳过并失效该目录缓存。
func (s *Service) List(ctx context.Context, accountID int64, parentID string, forceRefresh bool) ([]domain.FileItem, error) {
	parentID = cache.NormalizeDirParentID(parentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return nil, err
	}
	if s.cache == nil {
		return s.listFromDriver(ctx, accountID, parentID)
	}

	ttl := s.dirTTL(ctx, accountID)
	if forceRefresh {
		cache.InvalidateDirKeys(s.cache, accountID, parentID)
	}
	if ttl <= 0 || s.cache.DirIsCooling(accountID, parentID) {
		return s.listFromDriver(ctx, accountID, parentID)
	}

	key := cache.DirKey(accountID, parentID)
	items, hit, err := cache.GetOrLoadAs[cache.DirList](ctx, s.cache, key, ttl, func(callCtx context.Context) (cache.DirList, error) {
		if s.cache.DirIsCooling(accountID, parentID) {
			return s.listFromDriver(callCtx, accountID, parentID)
		}
		var list cache.DirList
		lerr := s.exec.Run(callCtx, accountID, func(drv driver.Driver) error {
			got, err := drv.ListFiles(callCtx, parentID)
			if err != nil {
				return err
			}
			list = got
			return nil
		})
		if lerr != nil {
			return nil, lerr
		}
		return list, nil
	})
	if err != nil {
		return nil, err
	}
	if hit {
		s.recordListHit(true)
	} else {
		s.recordListHit(false)
	}
	return items, nil
}

// ResolvePath 从 rootID 开始逐层解析相对路径，目录读取复用 List 的缓存与 singleflight。
func (s *Service) ResolvePath(ctx context.Context, accountID int64, rootID, relativePath string) (*domain.FileItem, error) {
	if relativePath == "" || strings.HasPrefix(relativePath, "/") || path.Clean(relativePath) != relativePath {
		return nil, domain.Errorf(domain.CodeValidation, "非法 STRM 相对路径")
	}
	if len(relativePath) > maxResolvedPathBytes {
		return nil, domain.Errorf(domain.CodeValidation, "STRM 相对路径过长")
	}

	parentID := rootID
	parts := strings.Split(relativePath, "/")
	if len(parts) > maxResolvedPathDepth {
		return nil, domain.Errorf(domain.CodeValidation, "STRM 路径层级过深")
	}
	for i, name := range parts {
		if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '\x00') {
			return nil, domain.Errorf(domain.CodeValidation, "非法 STRM 相对路径")
		}
		items, err := s.List(ctx, accountID, parentID, false)
		if err != nil {
			return nil, err
		}
		matched, err := findPathItem(items, name)
		if err != nil {
			return nil, err
		}
		if matched == nil {
			items, err = s.List(ctx, accountID, parentID, true)
			if err != nil {
				return nil, err
			}
			matched, err = findPathItem(items, name)
			if err != nil {
				return nil, err
			}
			if matched == nil {
				return nil, domain.Errorf(domain.CodeNotFound, "路径不存在：%s", strings.Join(parts[:i+1], "/"))
			}
		}
		if i < len(parts)-1 {
			if !matched.IsDir {
				return nil, domain.Errorf(domain.CodeNotFound, "路径不是目录：%s", strings.Join(parts[:i+1], "/"))
			}
			parentID = matched.ID
			continue
		}
		if matched.IsDir {
			return nil, domain.Errorf(domain.CodeValidation, "STRM 路径不能指向目录")
		}
		return matched, nil
	}
	return nil, domain.Errorf(domain.CodeNotFound, "文件不存在")
}

func findPathItem(items []domain.FileItem, name string) (*domain.FileItem, error) {
	var matched *domain.FileItem
	for i := range items {
		if items[i].Name != name {
			continue
		}
		if matched != nil {
			return nil, domain.Errorf(domain.CodeValidation, "路径存在同名项目：%s", name)
		}
		item := items[i]
		matched = &item
	}
	return matched, nil
}

func (s *Service) listFromDriver(ctx context.Context, accountID int64, parentID string) ([]domain.FileItem, error) {
	var items []domain.FileItem
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		got, err := drv.ListFiles(ctx, parentID)
		if err != nil {
			return err
		}
		items = got
		return nil
	})
	if err == nil {
		s.recordListHit(false)
	}
	return items, err
}

// ListAllFiles 走 STRM 清单模式：驱动支持 FullListLister 时一次拉取
// parentID 下全部文件（含子孙目录）；未实现返回 CodeNotImplement。
func (s *Service) ListAllFiles(ctx context.Context, accountID int64, parentID string) (driver.FullListResult, error) {
	if err := s.exec.Check(ctx, accountID); err != nil {
		return driver.FullListResult{}, err
	}
	var out driver.FullListResult
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		cap, ok := drv.(driver.FullListLister)
		if !ok {
			return domain.Errorf(domain.CodeNotImplement, "驱动不支持清单模式")
		}
		got, err := cap.ListAllFiles(ctx, parentID)
		if err != nil {
			return err
		}
		out = got
		return nil
	})
	return out, err
}

func (s *Service) SupportsFullList(ctx context.Context, accountID int64) (bool, error) {
	if err := s.exec.Check(ctx, accountID); err != nil {
		return false, err
	}
	var supported bool
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		_, supported = drv.(driver.FullListLister)
		return nil
	})
	return supported, err
}

// ResolveDirPath 反查目录完整远端路径（清单模式 pid→路径 补漏用）。
func (s *Service) ResolveDirPath(ctx context.Context, accountID int64, dirID string) (domain.RemoteDirPath, error) {
	if err := s.exec.Check(ctx, accountID); err != nil {
		return domain.RemoteDirPath{}, err
	}
	var out domain.RemoteDirPath
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		cap, ok := drv.(driver.FullListLister)
		if !ok {
			return domain.Errorf(domain.CodeNotImplement, "驱动不支持清单模式")
		}
		got, err := cap.ResolveDirPath(ctx, dirID)
		if err != nil {
			return err
		}
		out = got
		return nil
	})
	return out, err
}

// WarmAccount 挂载/联调前预热账号：强制刷新根目录列表，初始化驱动实例并触发 OAuth 被动续期。
func (s *Service) WarmAccount(ctx context.Context, accountID int64) error {
	_, err := s.List(ctx, accountID, "", true)
	return err
}

// Info 获取单文件信息：驱动未实现该能力时按 NOT_IMPLEMENT 降级。
func (s *Service) Info(ctx context.Context, accountID int64, fileID string) (*domain.FileItem, error) {
	if err := s.exec.Check(ctx, accountID); err != nil {
		return nil, err
	}
	if s.cache == nil {
		return s.infoFromDriver(ctx, accountID, fileID)
	}

	ttl := s.dirTTL(ctx, accountID)
	if ttl <= 0 {
		return s.infoFromDriver(ctx, accountID, fileID)
	}

	key := cache.FileInfoKey(accountID, fileID)
	info, _, err := cache.GetOrLoadAs[cache.FileInfo](ctx, s.cache, key, ttl, func(callCtx context.Context) (cache.FileInfo, error) {
		item, err := s.infoFromDriver(callCtx, accountID, fileID)
		if err != nil {
			return cache.FileInfo{}, err
		}
		return *item, nil
	})
	if err != nil {
		return nil, err
	}
	item := info
	return &item, nil
}

func (s *Service) infoFromDriver(ctx context.Context, accountID int64, fileID string) (*domain.FileItem, error) {
	var item *domain.FileItem
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		g, ok := drv.(driver.InfoGetter)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		got, err := g.GetFileInfo(ctx, fileID)
		if err != nil {
			return err
		}
		item = got
		return nil
	})
	return item, err
}

func (s *Service) DeleteFiles(ctx context.Context, accountID int64, fileIDs []string, parentID string) error {
	parentID = cache.NormalizeDirParentID(parentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return err
	}
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		deleter, ok := drv.(driver.Deleter)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		return deleter.DeleteFiles(ctx, fileIDs)
	})
	if err != nil {
		s.log.Warn("删除文件失败", "account_id", accountID, "count", len(fileIDs), "err", err)
		return err
	}
	if s.cache != nil && parentID != "" {
		cache.InvalidateDirKeys(s.cache, accountID, parentID)
	}
	s.log.Debug("删除文件成功", "account_id", accountID, "count", len(fileIDs), "parent_id", parentID)
	s.publishMutation(ctx, eventbus.FileMutated{AccountID: accountID, Op: "delete", ParentID: parentID, FileIDs: fileIDs})
	return nil
}

func (s *Service) MoveFiles(ctx context.Context, accountID int64, fileIDs []string, targetParentID, sourceParentID string) error {
	targetParentID = cache.NormalizeDirParentID(targetParentID)
	sourceParentID = cache.NormalizeDirParentID(sourceParentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return err
	}
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		mover, ok := drv.(driver.Mover)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		return mover.MoveFiles(ctx, fileIDs, targetParentID, sourceParentID)
	})
	if err != nil {
		s.log.Warn("移动文件失败", "account_id", accountID, "count", len(fileIDs), "err", err)
		return err
	}
	// 移动后源目录与目标目录的列表都变了，必须失效，否则 FUSE / API 会拿到陈旧列表。
	if s.cache != nil {
		cache.InvalidateDirKeys(s.cache, accountID, sourceParentID)
		cache.InvalidateDirKeys(s.cache, accountID, targetParentID)
	}
	s.log.Debug("移动文件成功", "account_id", accountID, "count", len(fileIDs), "source", sourceParentID, "target", targetParentID)
	s.publishMutation(ctx, eventbus.FileMutated{
		AccountID:   accountID,
		Op:          "move",
		ParentID:    targetParentID,
		OldParentID: sourceParentID,
		FileIDs:     fileIDs,
	})
	return nil
}

func (s *Service) CopyFiles(ctx context.Context, accountID int64, fileIDs []string, targetParentID string) error {
	targetParentID = cache.NormalizeDirParentID(targetParentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return err
	}
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		copier, ok := drv.(driver.Copier)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		return copier.CopyFiles(ctx, fileIDs, targetParentID)
	})
	if err != nil {
		s.log.Warn("复制文件失败", "account_id", accountID, "count", len(fileIDs), "err", err)
		return err
	}
	s.log.Debug("复制文件成功", "account_id", accountID, "count", len(fileIDs), "target", targetParentID)
	s.publishMutation(ctx, eventbus.FileMutated{AccountID: accountID, Op: "copy", ParentID: targetParentID})
	return nil
}

func (s *Service) RenameFile(ctx context.Context, accountID int64, fileID, newName, parentID string) error {
	parentID = cache.NormalizeDirParentID(parentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return err
	}
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		renamer, ok := drv.(driver.Renamer)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		return renamer.RenameFile(ctx, fileID, newName)
	})
	if err != nil {
		s.log.Warn("重命名失败", "account_id", accountID, "file_id", fileID, "new_name", newName, "err", err)
		return err
	}
	if s.cache != nil && parentID != "" {
		cache.InvalidateDirKeys(s.cache, accountID, parentID)
	}
	s.log.Debug("重命名成功", "account_id", accountID, "file_id", fileID, "new_name", newName)
	s.publishMutation(ctx, eventbus.FileMutated{AccountID: accountID, Op: "rename", ParentID: parentID, FileID: fileID})
	return nil
}

// MoveAndRename 跨目录移动并同时改名，返回改名后的最新 fileID。
//
// 为什么不能用 MoveFiles + RenameFile 简单拼接：IDPath 驱动（WebDAV / OpenList 等）的
// fileID 就是路径，MoveFiles 之后旧 fileID 立即失效。拿移动前的 ID 去 RenameFile，
// 改名这步必然失败；一旦上层把错误当成“改名没做成但文件已移走”而没往上抛，
// 调用方就会拿到“成功”，实际只移动没改名。
//
// 顺序：优先驱动原生单步能力 → 否则“移动(保持原名) → 按目标目录重新定位新 ID → 改名”，
// 最后统一校验目标目录里确实出现新名字；校验不过就回滚并返回错误，绝不假成功。
func (s *Service) MoveAndRename(ctx context.Context, accountID int64, fileID, oldName, sourceParentID, targetParentID, newName string) (string, error) {
	sourceParentID = cache.NormalizeDirParentID(sourceParentID)
	targetParentID = cache.NormalizeDirParentID(targetParentID)
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if strings.TrimSpace(fileID) == "" {
		return "", domain.Errorf(domain.CodeValidation, "缺少文件 ID")
	}
	if newName == "" {
		return "", domain.Errorf(domain.CodeValidation, "新名称不能为空")
	}
	if err := s.exec.Check(ctx, accountID); err != nil {
		return "", err
	}

	// 同目录：只是改名，不需要移动。
	if sourceParentID == targetParentID {
		if err := s.RenameFile(ctx, accountID, fileID, newName, targetParentID); err != nil {
			return "", err
		}
		return s.findChildIDRetry(ctx, accountID, targetParentID, newName)
	}

	// 跨目录但文件名不变（或调用方拿不到原名）：只做移动，最后再按新名字校验。
	if oldName == "" || oldName == newName {
		if err := s.MoveFiles(ctx, accountID, []string{fileID}, targetParentID, sourceParentID); err != nil {
			// 网关层的最终一致性：新建的目标目录在对方索引里可能还没生效，
			// 移动接口会报 not found，但文件实际上已经被移过去了。
			// 碰到这种情况必须先把结果核实清楚，否则会把已完成的操作报成
			// ENOENT，调用方（FUSE 的 mv、mdc 的整理）随后重试时源已不在，彻底失败。
			if id, ok := s.resolveMoved(ctx, accountID, targetParentID, newName); ok {
				s.log.Info("移动报错但目标已就位，按成功处理",
					"account_id", accountID, "parent_id", targetParentID, "name", newName, "err", err)
				return id, nil
			}
			// 核实不到就重试一次：目标目录刚建好时首次调用可能必然落空。
			time.Sleep(800 * time.Millisecond)
			if retryErr := s.MoveFiles(ctx, accountID, []string{fileID}, targetParentID, sourceParentID); retryErr == nil {
				if id, retryFindErr := s.findChildIDRetry(ctx, accountID, targetParentID, newName); retryFindErr == nil {
					return id, nil
				}
			} else if id, ok := s.resolveMoved(ctx, accountID, targetParentID, newName); ok {
				s.log.Info("重试移动报错但目标已就位，按成功处理",
					"account_id", accountID, "parent_id", targetParentID, "name", newName, "err", retryErr)
				return id, nil
			}
			return "", err
		}
		newID, err := s.findChildIDRetry(ctx, accountID, targetParentID, newName)
		if err != nil {
			return "", domain.Errorf(domain.CodeDriverError, "移动后目标目录中找不到 %q", newName)
		}
		return newID, nil
	}

	// 跨目录 + 改名：优先用驱动原生单步能力（一条 MOVE 完成，没有中间态）。
	singleShot := false
	if err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		mr, ok := drv.(driver.MoveRenamer)
		if !ok {
			return nil
		}
		singleShot = true
		return mr.MoveAndRename(ctx, fileID, targetParentID, newName)
	}); err != nil {
		s.log.Warn("移动+改名失败", "account_id", accountID, "file_id", fileID, "old_name", oldName, "new_name", newName, "err", err)
		s.invalidateDirs(accountID, sourceParentID, targetParentID)
		return "", err
	}

	if !singleShot {
		// 回退实现：先移动（保持原名），再用移动后的真实 ID 改名。
		if err := s.MoveFiles(ctx, accountID, []string{fileID}, targetParentID, sourceParentID); err != nil {
			return "", err
		}
		movedID, lookupErr := s.findChildIDRetry(ctx, accountID, targetParentID, oldName)
		if lookupErr != nil {
			// 定位不到就不要拿旧 ID 硬改（旧路径已失效），尽力移回源目录后报错。
			s.rollbackMove(ctx, accountID, fileID, "", []string{oldName}, sourceParentID, targetParentID)
			return "", domain.Errorf(domain.CodeDriverError, "移动后未能在目标目录定位到 %q：%v", oldName, lookupErr)
		}
		if err := s.RenameFile(ctx, accountID, movedID, newName, targetParentID); err != nil {
			s.rollbackMove(ctx, accountID, movedID, movedID, []string{oldName}, sourceParentID, targetParentID)
			return "", err
		}
	}

	// 最终校验：目标目录里必须出现新名字，否则不把“成功”报给调用方。
	newID, err := s.findChildIDRetry(ctx, accountID, targetParentID, newName)
	if err != nil {
		s.log.Error("移动+改名后校验失败",
			"account_id", accountID,
			"file_id", fileID,
			"old_name", oldName,
			"new_name", newName,
			"target_parent_id", targetParentID,
			"single_shot", singleShot,
		)
		s.rollbackMove(ctx, accountID, fileID, "", []string{newName, oldName}, sourceParentID, targetParentID)
		return "", domain.Errorf(domain.CodeDriverError, "移动+改名未生效：目标目录中找不到 %q", newName)
	}

	s.log.Debug("移动+改名成功", "account_id", accountID, "file_id", fileID, "new_id", newID, "new_name", newName, "target", targetParentID)
	if singleShot {
		// 回退路径的 MoveFiles / RenameFile 已各自发过事件，单步路径需要补一条。
		s.publishMutation(ctx, eventbus.FileMutated{
			AccountID:   accountID,
			Op:          "move",
			ParentID:    targetParentID,
			OldParentID: sourceParentID,
			FileIDs:     []string{newID},
		})
	}
	return newID, nil
}

// findChildIDRetry 是 findChildID 的容错版本。
//
// 网盘列表普遍存在最终一致性：移动/改名刚返回成功时，即使强制刷新也可能还看不到新条目。
// 只查一次就判定“没找到”，会把已经成功完成的移动报成失败——上层（FUSE 的 rename、
// mdc 的整理流程）随后重试时源已不在，于是又变成 ENOENT，最终表现为“一堆失败但文件其实动了”。
// 这里按短退避多查几次，给列表一点追平的时间。
func (s *Service) findChildIDRetry(ctx context.Context, accountID int64, parentID, name string) (string, error) {
	delays := []time.Duration{0, 300 * time.Millisecond, 700 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond, 3000 * time.Millisecond}
	var lastErr error
	for _, delay := range delays {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
		id, err := s.findChildID(ctx, accountID, parentID, name)
		if err == nil {
			return id, nil
		}
		lastErr = err
	}
	return "", lastErr
}

// resolveMoved 在移动调用报错后确认目标目录里是否已经有同名文件：
// 有则说明这次移动的结果其实已经存在（重试场景），可以按成功返回。
func (s *Service) resolveMoved(ctx context.Context, accountID int64, targetParentID, name string) (string, bool) {
	if strings.TrimSpace(name) == "" {
		return "", false
	}
	id, err := s.findChildIDRetry(ctx, accountID, targetParentID, name)
	if err != nil {
		return "", false
	}
	return id, true
}

// findChildID 在指定目录里按名字查真实 fileID。强制刷新，确保看到刚发生的改动
// （IDPath 驱动的路径 ID 在移动/改名后会变，不能拿旧 ID 当新 ID 用）。
func (s *Service) findChildID(ctx context.Context, accountID int64, parentID, name string) (string, error) {
	items, err := s.List(ctx, accountID, parentID, true)
	if err != nil {
		return "", err
	}
	for _, it := range items {
		if it.Name == name {
			return it.ID, nil
		}
	}
	return "", domain.Errorf(domain.CodeNotFound, "目标目录中没有 %q", name)
}

// rollbackMove 尽力把文件移回源目录；失败只记日志，不覆盖原始错误。
//
// candidateNames 按顺序尝试：改名没生效时目标目录里还是旧名字，
// 只看新名字会定位不到，回滚就会白跑一趟。
func (s *Service) rollbackMove(ctx context.Context, accountID int64, fileID, idInTarget string, candidateNames []string, sourceParentID, targetParentID string) {
	id := strings.TrimSpace(idInTarget)
	if id == "" {
		for _, name := range candidateNames {
			if name == "" {
				continue
			}
			if resolved, err := s.findChildID(ctx, accountID, targetParentID, name); err == nil {
				id = resolved
				break
			}
		}
	}
	if id == "" {
		id = fileID
	}
	if err := s.MoveFiles(ctx, accountID, []string{id}, sourceParentID, targetParentID); err != nil {
		s.log.Error("FUSE move+rename 回滚失败",
			"account_id", accountID,
			"file_id", id,
			"source_parent_id", sourceParentID,
			"target_parent_id", targetParentID,
			"err", err,
		)
	}
}

func (s *Service) invalidateDirs(accountID int64, parentIDs ...string) {
	if s.cache == nil {
		return
	}
	for _, id := range parentIDs {
		cache.InvalidateDirKeys(s.cache, accountID, id)
	}
}

func (s *Service) CreateFolder(ctx context.Context, accountID int64, parentID, name string) (*domain.FileItem, error) {
	parentID = cache.NormalizeDirParentID(parentID)
	if err := s.exec.Check(ctx, accountID); err != nil {
		return nil, err
	}
	var item *domain.FileItem
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		creator, ok := drv.(driver.FolderCreator)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		got, err := creator.CreateFolder(ctx, parentID, name)
		if err != nil {
			return err
		}
		item = got
		return nil
	})
	if err != nil {
		s.log.Warn("创建文件夹失败", "account_id", accountID, "name", name, "err", err)
		return nil, err
	}
	s.log.Debug("创建文件夹成功", "account_id", accountID, "name", name, "parent_id", parentID)
	s.publishMutation(ctx, eventbus.FileMutated{
		AccountID: accountID,
		Op:        "create",
		ParentID:  parentID,
		FileID:    item.ID,
		FileName:  item.Name,
		FileSize:  item.Size,
		IsDir:     item.IsDir,
		ModTime:   item.ModTime,
	})
	return item, nil
}

// UploadLocal 从服务器本地临时文件上传到网盘；成功后同步失效父目录缓存并发布 FileMutated。
func (s *Service) UploadLocal(ctx context.Context, accountID int64, req driver.LocalUploadRequest) (*driver.LocalUploadResult, error) {
	if err := s.exec.Check(ctx, accountID); err != nil {
		return nil, err
	}
	var result *driver.LocalUploadResult
	err := s.exec.Run(ctx, accountID, func(drv driver.Driver) error {
		uploader, ok := drv.(driver.LocalUploader)
		if !ok {
			return domain.Errf(domain.CodeNotImplement)
		}
		r, err := uploader.UploadLocalFile(ctx, req)
		if err != nil {
			return err
		}
		result = r
		return nil
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			s.log.Debug("上传文件已取消", "account_id", accountID, "name", req.FileName)
		} else {
			s.log.Warn("上传文件失败", "account_id", accountID, "name", req.FileName, "error", err.Error())
		}
		return nil, err
	}
	s.log.Debug("上传文件成功", "account_id", accountID, "name", result.FileName, "size", result.Size)
	parentID := cache.NormalizeDirParentID(req.ParentID)
	resolvedParentID := cache.NormalizeDirParentID(result.ParentID)
	if s.cache != nil && resolvedParentID != "" && resolvedParentID != parentID {
		cache.InvalidateDirKeys(s.cache, accountID, resolvedParentID)
	}
	mut := eventbus.FileMutated{
		AccountID: accountID,
		Op:        "create",
		ParentID:  parentID,
		FileID:    result.FileID,
		FileName:  result.FileName,
		FileSize:  result.Size,
	}
	if req.ModTime != nil && !req.ModTime.IsZero() {
		mut.ModTime = *req.ModTime
	}
	s.publishMutation(ctx, mut)
	return result, nil
}

// NotifyCreated 用于绕过 file.Service 写路径完成创建时，补发标准写后失效事件。
// 例如跨盘秒传命中后由驱动直接落文件，需要调用此方法清理目标目录缓存。
func (s *Service) NotifyCreated(ctx context.Context, accountID int64, parentID, fileID, fileName string, fileSize int64, isDir bool) {
	s.publishMutation(ctx, eventbus.FileMutated{
		AccountID: accountID,
		Op:        "create",
		ParentID:  parentID,
		FileID:    fileID,
		FileName:  fileName,
		FileSize:  fileSize,
		IsDir:     isDir,
	})
}

func (s *Service) recordListHit(hit bool) {
	if s.listHits == nil {
		return
	}
	if hit {
		s.listHits.RecordHit()
	} else {
		s.listHits.RecordMiss()
	}
}

// DirCacheTTL 返回目录/WebDAV 路径缓存 TTL。
func (s *Service) DirCacheTTL(ctx context.Context, accountID int64) time.Duration {
	return s.dirTTL(ctx, accountID)
}

// 先同步失效再发事件，避免写后重列命中旧缓存。
func (s *Service) publishMutation(ctx context.Context, e eventbus.FileMutated) {
	e.ParentID = cache.NormalizeDirParentID(e.ParentID)
	e.OldParentID = cache.NormalizeDirParentID(e.OldParentID)
	if s.cache != nil {
		cache.ApplyMutation(s.cache, e)
	}
	if s.bus != nil {
		s.bus.Publish(ctx, e)
	}
}

// TTL：全局关>账号 cache_ttl>全局默认；账号 0=禁用。
func (s *Service) dirTTL(ctx context.Context, accountID int64) time.Duration {
	if s.settings != nil && !s.settings.Bool(settings.KeyCacheEnabled) {
		return 0
	}
	if s.accounts != nil {
		if acc, err := s.accounts.Get(ctx, accountID); err == nil && acc != nil {
			if minutes, ok := parseCacheTTLMinutes(acc.Config); ok {
				if minutes <= 0 {
					return 0
				}
				return time.Duration(minutes) * time.Minute
			}
		}
	}
	return s.globalDirTTL()
}

// globalDirTTL 返回全局默认目录缓存时长；settings 不可用时回落兜底常量。
func (s *Service) globalDirTTL() time.Duration {
	if s.settings == nil {
		return defaultDirTTL
	}
	minutes := s.settings.Int(settings.KeyCacheTTL)
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

func parseCacheTTLMinutes(configJSON string) (int, bool) {
	s := strings.TrimSpace(configJSON)
	if s == "" || s == "{}" {
		return 0, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return 0, false
	}
	raw, ok := m["cache_ttl"]
	if !ok {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if n, err := num.Int64(); err == nil {
			return int(n), true
		}
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		str = strings.TrimSpace(str)
		if str == "" {
			return 0, false
		}
		if n, err := strconv.Atoi(str); err == nil {
			return n, true
		}
	}
	return 0, false
}
