//go:build fuse

package fuse

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"litepan/internal/domain"
	"litepan/internal/playback"
)

type cloudDir struct {
	fs.Inode
	b    *backend
	item domain.FileItem
	// freshAt 非零表示本会话内刚创建/刚改名：短时间内跳过一致性校验，
	// 避免网盘列表的最终一致性把刚建好的节点误判成幽灵。
	freshAt time.Time
}

var (
	_ fs.NodeLookuper  = (*cloudDir)(nil)
	_ fs.NodeReaddirer = (*cloudDir)(nil)
	_ fs.NodeGetattrer = (*cloudDir)(nil)
	_ fs.NodeOpendirer = (*cloudDir)(nil)
	_ fs.NodeMkdirer   = (*cloudDir)(nil)
	_ fs.NodeCreater   = (*cloudDir)(nil)
	_ fs.NodeUnlinker  = (*cloudDir)(nil)
	_ fs.NodeRmdirer   = (*cloudDir)(nil)
	_ fs.NodeRenamer   = (*cloudDir)(nil)
)

func (d *cloudDir) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fillDirAttr(&out.Attr, d.b, d.item)
	return 0
}

func (d *cloudDir) Opendir(_ context.Context) syscall.Errno { return 0 }

func (d *cloudDir) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	items, err := d.b.deps.Files.List(ctx, d.b.accountID(), d.item.ID, false)
	if err != nil {
		return nil, errnoFor(err)
	}
	entries := make([]fuse.DirEntry, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		mode := fuse.S_IFREG
		if it.IsDir {
			mode = fuse.S_IFDIR
		}
		seen[it.Name] = struct{}{}
		entries = append(entries, fuse.DirEntry{
			Name: it.Name,
			Mode: uint32(mode),
			Ino:  fileIno(d.b.accountID(), it.ID),
		})
	}
	// 合并本会话内已创建、但网盘列表尚未可见的 staging 文件，保证刚写入的文件立即可见。
	// 但已确定失败/取消的 staging 节点不能合并：它们永远不会产出云端文件，
	// 一旦被列出来，内核就会把它当成真实条目缓存住，之后 rename 报 EEXIST、
	// copy 写打开报 EROFS（看起来像“文件已存在”/“只读文件系统”）。
	var staleStaging []*stagingFile
	for name, ch := range d.Children() {
		if _, ok := seen[name]; ok {
			continue
		}
		st, ok := ch.Operations().(*stagingFile)
		if !ok {
			continue
		}
		if st.stale(ctx) {
			staleStaging = append(staleStaging, st)
			continue
		}
		entries = append(entries, fuse.DirEntry{
			Name: name,
			Mode: fuse.S_IFREG,
			Ino:  ch.StableAttr().Ino,
		})
		seen[name] = struct{}{}
	}
	for _, st := range staleStaging {
		d.dropStagingNode(st)
	}
	return fs.NewListDirStream(entries), 0
}

func (d *cloudDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	// 先查本会话内存节点：刚创建、尚未在网盘列表可见的 staging 文件与新建目录优先命中。
	if ch := d.GetChild(name); ch != nil {
		switch n := ch.Operations().(type) {
		case *stagingFile:
			// 失效的 staging 节点当成不存在：回收后继续走云端查询（大概率 ENOENT）。
			if n.stale(ctx) {
				d.dropStagingNode(n)
				break
			}
			var a fuse.AttrOut
			if errno := n.Getattr(ctx, nil, &a); errno != 0 {
				return nil, errno
			}
			out.Attr = a.Attr
			return ch, 0
		case *cloudDir:
			if errno := d.healStaleChild(ctx, name, n.freshAt); errno != 0 {
				return nil, errno
			}
			fillEntryAttr(out, d.b, n.item)
			return ch, 0
		case *cloudFile:
			if errno := d.healStaleChild(ctx, name, n.freshAt); errno != 0 {
				return nil, errno
			}
			fillEntryAttr(out, d.b, n.item)
			return ch, 0
		}
	}
	item, errno := d.lookupChildItem(ctx, name)
	if errno != 0 {
		return nil, errno
	}
	child := d.newChild(ctx, item)
	if child == nil {
		return nil, syscall.EIO
	}
	fillEntryAttr(out, d.b, item)
	return child, 0
}

func (d *cloudDir) newChild(ctx context.Context, item domain.FileItem) *fs.Inode {
	ino := fileIno(d.b.accountID(), item.ID)
	if item.IsDir {
		return d.NewPersistentInode(ctx, &cloudDir{b: d.b, item: item}, fs.StableAttr{
			Ino:  ino,
			Mode: fuse.S_IFDIR,
		})
	}
	return d.NewPersistentInode(ctx, &cloudFile{b: d.b, item: item}, fs.StableAttr{
		Ino:  ino,
		Mode: fuse.S_IFREG,
	})
}

func (d *cloudDir) Mkdir(ctx context.Context, name string, _ uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	name, errno := normalizeChildName(name)
	if errno != 0 {
		return nil, errno
	}
	// 同名残留节点先丢掉：旧版本留下的幽灵会让后续 rename / lookup 一路 ENOENT。
	d.RmChild(name)
	item, err := d.b.deps.Files.CreateFolder(ctx, d.b.accountID(), d.item.ID, name)
	if err != nil {
		return nil, errnoFor(err)
	}
	if item == nil {
		return nil, syscall.EIO
	}
	child := d.newChild(ctx, *item)
	if child == nil {
		return nil, syscall.EIO
	}
	markFresh(child)
	fillEntryAttr(out, d.b, *item)
	return child, 0
}

func (d *cloudDir) Unlink(ctx context.Context, name string) syscall.Errno {
	name, errno := normalizeChildName(name)
	if errno != 0 {
		return errno
	}
	if ch := d.GetChild(name); ch != nil {
		if st, ok := ch.Operations().(*stagingFile); ok {
			errno := d.unlinkStaging(st)
			// 必须连节点一起摘掉：stagingFile 会在 Readdir 里被合并成真实条目，
			// 只删临时文件会让这个不存在的文件一直“看得见”，后续 rename/copy 撞上它。
			d.RmChild(name)
			return errno
		}
	}
	item, errno := d.lookupChildItem(ctx, name)
	if errno != 0 {
		return errno
	}
	if item.IsDir {
		return syscall.EISDIR
	}
	if err := d.b.deps.Files.DeleteFiles(ctx, d.b.accountID(), []string{item.ID}, d.item.ID); err != nil {
		return errnoFor(err)
	}
	return 0
}

func (d *cloudDir) Rmdir(ctx context.Context, name string) syscall.Errno {
	name, errno := normalizeChildName(name)
	if errno != 0 {
		return errno
	}
	var (
		target *cloudDir
		item   domain.FileItem
	)
	if ch := d.GetChild(name); ch != nil {
		if dir, ok := ch.Operations().(*cloudDir); ok {
			target = dir
			item = dir.item
		}
	}
	if target == nil {
		got, errno := d.lookupChildItem(ctx, name)
		if errno != 0 {
			return errno
		}
		if !got.IsDir {
			return syscall.ENOTDIR
		}
		item = got
	}
	// rmdir 必须拒绝非空目录：底层驱动的 DeleteFiles 会把目录整体移入回收站，
	// 不校验就等于“删除非空目录也报成功”。外部工具（如 mdc-ng 的 fs_guard 探测）
	// 正是靠 rmdir 是否返回 ENOTEMPTY 判断该挂载能否安全清理空目录；
	// 缺了这个校验，整片挂载会被标记为不安全，空目录清理永久失效。
	if errno := d.ensureDirEmpty(ctx, target, item); errno != 0 {
		return errno
	}
	if err := d.b.deps.Files.DeleteFiles(ctx, d.b.accountID(), []string{item.ID}, d.item.ID); err != nil {
		return errnoFor(err)
	}
	return 0
}

// ensureDirEmpty 判断待删除目录是否为空。
// 本会话内存里的子节点（尤其尚未上传完成的 staging 文件）不会出现在云端列表，
// 但确实占着目录，必须算作非空；失效的 staging 节点按 Readdir 的语义回收、不算。
func (d *cloudDir) ensureDirEmpty(ctx context.Context, target *cloudDir, item domain.FileItem) syscall.Errno {
	if target != nil {
		for _, ch := range target.Children() {
			if st, ok := ch.Operations().(*stagingFile); ok && st.stale(ctx) {
				target.dropStagingNode(st)
				continue
			}
			return syscall.ENOTEMPTY
		}
	}
	// 强制刷新：本地目录缓存可能还是几分钟前的，会把“已经有文件”判成空。
	items, err := d.b.deps.Files.List(ctx, d.b.accountID(), item.ID, true)
	if err != nil {
		// 查不到不等于空，保守拒绝删除。
		return errnoFor(err)
	}
	if len(items) > 0 {
		return syscall.ENOTEMPTY
	}
	return 0
}

func (d *cloudDir) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	name, errno := normalizeChildName(name)
	if errno != 0 {
		return errno
	}
	newName, errno = normalizeChildName(newName)
	if errno != 0 {
		return errno
	}
	if flags != 0 {
		return syscall.EINVAL
	}
	targetDir, ok := newParent.(*cloudDir)
	if !ok {
		return syscall.EXDEV
	}
	if targetDir.b.mount == nil || d.b.mount == nil || targetDir.b.mount.ID != d.b.mount.ID {
		return syscall.EXDEV
	}
	// 目标名冲突检查（内存节点优先）。
	// 例外：内存里那个同名节点是已经失效的 staging 残留（永远不会有云端文件），
	// 它不算冲突，否则一次写入失败会让这个名字永久不可用。
	if ch := targetDir.GetChild(newName); ch != nil {
		if st, ok := ch.Operations().(*stagingFile); ok && st.stale(ctx) {
			targetDir.dropStagingNode(st)
		} else {
			return syscall.EEXIST
		}
	}
	if _, found, errno := targetDir.lookupChildItemIfExists(ctx, newName); errno != 0 {
		return errno
	} else if found {
		return syscall.EEXIST
	}
	// 源优先取本会话内存节点：刚创建、尚未在网盘列表可见的 staging 文件与新建目录。
	if src := d.GetChild(name); src != nil {
		switch n := src.Operations().(type) {
		case *stagingFile:
			if n.stale(ctx) {
				d.dropStagingNode(n)
				return syscall.ENOENT
			}
			return d.renameStaging(ctx, n, targetDir, newName)
		case *cloudDir:
			if errno := d.renameNode(ctx, name, &n.item, &n.freshAt, targetDir, newName); errno != 0 {
				return errno
			}
			return 0
		case *cloudFile:
			if errno := d.renameNode(ctx, name, &n.item, &n.freshAt, targetDir, newName); errno != 0 {
				return errno
			}
			return 0
		}
	}
	item, errno := d.lookupChildItem(ctx, name)
	if errno != 0 {
		return errno
	}
	return d.renameNode(ctx, name, &item, nil, targetDir, newName)
}

// renameNode 执行重命名，并把客户端的节点状态对齐到服务端结果。
//
// 更新 item 是必须的：IDPath 驱动（如 WebDAV / OpenList）的 fileID 就是路径，
// 移动或改名之后旧 ID 立即失效；不更新就会让后续 stat/open 拿着不存在的旧路径
// 去请求，表现为幽灵条目 / EEXIST / ENOENT。“成功”必须意味着本地状态与云端一致。
//
// 失败时清掉两侧同名子节点：失败意味着我们已经无法保证内存节点与云端一致，
// 留着它就会变成幽灵（内核据此报 EEXIST，且不再把请求交给我们）。
func (d *cloudDir) renameNode(ctx context.Context, name string, item *domain.FileItem, freshAt *time.Time, targetDir *cloudDir, newName string) syscall.Errno {
	newID, errno := d.renameRemote(ctx, *item, targetDir, newName)
	if errno != 0 {
		d.RmChild(name)
		targetDir.RmChild(newName)
		return errno
	}
	if newID != "" {
		item.ID = newID
	}
	item.Name = newName
	if freshAt != nil {
		*freshAt = time.Now()
	}
	return 0
}

// renameStaging 处理本会话内刚创建、尚未在网盘列表可见的 staging 文件改名：
// 更新节点名，并联动修改未开始的上传任务目标名与目标目录。
func (d *cloudDir) renameStaging(ctx context.Context, st *stagingFile, targetDir *cloudDir, newName string) syscall.Errno {
	st.mu.Lock()
	oldName := st.name
	taskID := st.taskID
	st.mu.Unlock()
	if targetDir.item.ID == d.item.ID && oldName == newName {
		return 0
	}
	st.mu.Lock()
	st.name = newName
	if targetDir.item.ID != d.item.ID {
		st.parentID = targetDir.item.ID
		st.displayPath = targetDir.targetDisplayPath()
	}
	st.mu.Unlock()

	if taskID != "" && st.uploads != nil {
		newTarget := ""
		newDisplay := ""
		if targetDir.item.ID != d.item.ID {
			newTarget = targetDir.item.ID
			newDisplay = targetDir.targetDisplayPath()
		}
		applied, err := st.uploads.RenameTask(ctx, taskID, newName, newTarget, newDisplay)
		if err != nil && d.b.deps.Log != nil {
			d.b.deps.Log.Warn("FUSE staging rename 更新上传任务失败",
				"task_id", taskID,
				"old_name", oldName,
				"new_name", newName,
				"err", err,
			)
		}
		if applied {
			return 0
		}
		// 任务已经结束（上传完成），改名没能落到上传任务上：文件现在已经在云端，
		// 必须对云端改名，否则本地名字变了、云端还是旧名，而调用方却以为成功。
		return d.renameFinishedStaging(ctx, targetDir, oldName, newName)
	}
	if st.uploads == nil {
		return d.renameFinishedStaging(ctx, targetDir, oldName, newName)
	}
	return 0
}

// renameFinishedStaging 处理"上传已完成、但改名只改了本地节点"的情况：补一次云端改名/移动。
func (d *cloudDir) renameFinishedStaging(ctx context.Context, targetDir *cloudDir, oldName, newName string) syscall.Errno {
	src, found, errno := d.lookupChildItemIfExists(ctx, oldName)
	if errno != 0 {
		return errno
	}
	if !found {
		// 云端还看不到（极短窗口内的最终一致性），交给上传任务后续处理，不当成失败。
		return 0
	}
	// 统一交给 file.Service：内部会用「移动后的新 ID」去改名、做最终校验并回滚。
	// 这里不能自己拼 MoveFiles + RenameFile：IDPath 驱动（路径即 ID）移动后旧 ID 立即失效，
	// 拿旧 ID 去改名必然 404 source file not found，而移动其实已经生效，
	// 结果是“文件到目标了、调用方却收到 ENOENT”，外部工具（mdc / mv）会一直重试到失败。
	if _, err := d.b.deps.Files.MoveAndRename(ctx, d.b.accountID(), src.ID, oldName, d.item.ID, targetDir.item.ID, newName); err != nil {
		return errnoFor(err)
	}
	return 0
}

// renameRemote 对网盘上已存在的文件或目录执行移动与改名，返回最新 fileID。
func (d *cloudDir) renameRemote(ctx context.Context, item domain.FileItem, targetDir *cloudDir, newName string) (string, syscall.Errno) {
	if targetDir.item.ID == d.item.ID && item.Name == newName {
		return item.ID, 0
	}
	// 把目录移到它自己上：直接拒绝，不要落到下面的移动分支（那样会把目录搬进自己里）。
	if item.IsDir && targetDir.item.ID == item.ID {
		return "", syscall.EINVAL
	}
	if targetDir.item.ID != d.item.ID {
		// 跨目录（可同时改名）：交给 file.Service 统一处理——用移动后的新 ID 改名、
		// 校验最终文件名、失败回滚。这里不能自己拼接两步：IDPath 驱动移动后旧 ID 已失效，
		// 那时候再拿旧 ID 去改名只会白跑一趟，而返回值才是调用方唯一的依据。
		newID, err := d.b.deps.Files.MoveAndRename(ctx, d.b.accountID(), item.ID, item.Name, d.item.ID, targetDir.item.ID, newName)
		if err != nil {
			return "", errnoFor(err)
		}
		return newID, 0
	}
	// 同目录：只改名。
	if err := d.b.deps.Files.RenameFile(ctx, d.b.accountID(), item.ID, newName, d.item.ID); err != nil {
		return "", errnoFor(err)
	}
	return d.resolveChildID(ctx, item, newName), 0
}

// resolveChildID 在改名后解析子项的新 fileID。IDPath 驱动的路径 ID 随名字变化，
// 必须回查；IDStable 驱动直接沿用原 ID。
func (d *cloudDir) resolveChildID(ctx context.Context, item domain.FileItem, name string) string {
	if item.IDKind != domain.IDPath {
		return item.ID
	}
	items, err := d.b.deps.Files.List(ctx, d.b.accountID(), d.item.ID, true)
	if err != nil {
		return ""
	}
	for _, it := range items {
		if it.Name == name {
			return it.ID
		}
	}
	return ""
}

// unlinkStaging 删除本会话内刚创建、尚未在网盘列表可见的 staging 文件：
// 取消对应的上传任务并清理本地临时文件。
func (d *cloudDir) unlinkStaging(st *stagingFile) syscall.Errno {
	st.mu.Lock()
	taskID := st.taskID
	tempPath := st.tempPath
	st.mu.Unlock()
	if taskID != "" && st.uploads != nil {
		if _, err := st.uploads.Delete(context.Background(), taskID, false); err != nil && d.b.deps.Log != nil {
			d.b.deps.Log.Warn("FUSE staging unlink 取消上传任务失败",
				"task_id", taskID,
				"err", err,
			)
		}
	}
	if tempPath != "" {
		_ = os.Remove(tempPath)
	}
	return 0
}

func (d *cloudDir) lookupChildItem(ctx context.Context, name string) (domain.FileItem, syscall.Errno) {
	item, found, errno := d.lookupChildItemIfExists(ctx, name)
	if errno != 0 {
		return domain.FileItem{}, errno
	}
	if !found {
		return domain.FileItem{}, syscall.ENOENT
	}
	return item, 0
}

func (d *cloudDir) lookupChildItemIfExists(ctx context.Context, name string) (domain.FileItem, bool, syscall.Errno) {
	return d.lookupChildItemIfExistsOpt(ctx, name, false)
}

// lookupChildItemIfExistsOpt 允许指定是否强制刷新网盘列表（跳过本地缓存）。
func (d *cloudDir) lookupChildItemIfExistsOpt(ctx context.Context, name string, forceRefresh bool) (domain.FileItem, bool, syscall.Errno) {
	items, err := d.b.deps.Files.List(ctx, d.b.accountID(), d.item.ID, forceRefresh)
	if err != nil {
		return domain.FileItem{}, false, errnoFor(err)
	}
	for _, it := range items {
		if it.Name == name {
			return it, true, 0
		}
	}
	return domain.FileItem{}, false, 0
}

// staleGrace 是本会话新建节点的保护窗口：网盘目录列表存在最终一致性，
// 刚建好的条目可能短暂不在列表里，这段时间内不做过期判定。
const staleGrace = 5 * time.Second

// healStaleChild 校验内存子节点是否仍然对应网盘上的真实条目，并清理幽灵节点。
//
// 背景：旧版本 rename 失败时也返回成功，go-fuse 据此把 inode 挂到新名字上，
// 而网盘上并没有那个条目 —— 形成幽灵节点。幽灵会让内核认为该名字已存在：
// mkdir 直接 EEXIST、rename 进入后下一层 ENOENT，且请求根本到不了本进程的
// 各个处理函数（日志里什么都看不到）。所以只能在 Lookup 阶段自愈：网盘上查不到
// 就丢弃节点并返回 ENOENT，让内核跟着丢掉对应的 dentry。
func (d *cloudDir) healStaleChild(ctx context.Context, name string, freshAt time.Time) syscall.Errno {
	if !freshAt.IsZero() && time.Since(freshAt) < staleGrace {
		return 0
	}
	// 必须强制刷新：新建目录可能还没进本地缓存，拿缓存判定会把健康节点当幽灵删掉，
	// 后续 rename / lookup 直接 ENOENT（mdc 一类外部工具的整理流程就是这样炸的）。
	_, found, errno := d.lookupChildItemIfExistsOpt(ctx, name, true)
	// 列表本身失败（驱动抖动/网络）不能当作条目不存在，否则会误删健康节点。
	if errno != 0 || found {
		return 0
	}
	// 强制刷新也看不到，再给列表一点追平时间后复查一次，避免最终一致性误删。
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(300 * time.Millisecond):
	}
	_, found, errno = d.lookupChildItemIfExistsOpt(ctx, name, true)
	if errno != 0 || found {
		return 0
	}
	d.RmChild(name)
	if d.b.deps.Log != nil {
		d.b.deps.Log.Warn("FUSE 清理幽灵节点", "name", name, "parent_id", d.item.ID)
	}
	return syscall.ENOENT
}

// dropStagingNode 回收一个已经失效的 staging 节点：摘掉 dentry、取消/删除它背后的
// 上传任务、删掉本地临时文件。
//
// 不回收的后果不是“多一个不可见的节点”：Readdir 会把 staging 节点合并进目录列表，
// 于是它看起来就是一个真实文件，内核也会把它缓存成已存在 —— 之后同名 rename 报
// EEXIST、copy 打开报 EROFS。一次上传失败就能让一个文件名永久不可用。
func (d *cloudDir) dropStagingNode(st *stagingFile) {
	if st == nil {
		return
	}
	st.mu.RLock()
	name := st.name
	taskID := st.taskID
	uploads := st.uploads
	st.mu.RUnlock()
	d.RmChild(name)
	if taskID != "" && uploads != nil {
		if _, err := uploads.Delete(context.Background(), taskID, false); err != nil && d.b.deps.Log != nil {
			d.b.deps.Log.Debug("FUSE staging 回收时删除上传任务失败", "task_id", taskID, "err", err)
		}
	}
	st.recycle()
	if d.b.deps.Log != nil {
		d.b.deps.Log.Debug("FUSE 回收失效 staging 节点", "name", name, "parent_id", d.item.ID)
	}
}

// markFresh 给本次会话新建/刚改名的节点打上保护窗口。
func markFresh(inode *fs.Inode) {
	if inode == nil {
		return
	}
	switch n := inode.Operations().(type) {
	case *cloudDir:
		n.freshAt = time.Now()
	case *cloudFile:
		n.freshAt = time.Now()
	}
}

func normalizeChildName(name string) (string, syscall.Errno) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return "", syscall.EINVAL
	}
	return name, 0
}

type cloudFile struct {
	fs.Inode
	b    *backend
	item domain.FileItem
	// freshAt 含义同 cloudDir.freshAt。
	freshAt time.Time
}

var (
	_ fs.NodeGetattrer = (*cloudFile)(nil)
	_ fs.NodeOpener    = (*cloudFile)(nil)
	_ fs.NodeReader    = (*cloudFile)(nil)
	_ fs.FileReleaser  = (*remoteHandle)(nil)
)

func (f *cloudFile) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fillFileAttr(&out.Attr, f.b, f.item)
	return 0
}

func (f *cloudFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY {
		return nil, 0, syscall.EROFS
	}
	if f.b.deps.Playback == nil {
		return nil, 0, syscall.EIO
	}
	reader, err := f.b.deps.Playback.OpenRemoteReader(ctx, f.b.accountID(), f.item.ID, "")
	if err != nil {
		return nil, 0, errnoFor(err)
	}
	if reader.Size() > 0 {
		f.item.Size = reader.Size()
	}
	return &remoteHandle{reader: reader}, 0, 0
}

func (f *cloudFile) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	h, ok := fh.(*remoteHandle)
	if !ok || h.reader == nil {
		return nil, syscall.EIO
	}
	var n int
	var err error
	if rc := f.b.deps.ReadCache; rc != nil && rc.Enabled(ctx) {
		n, err = rc.ReadAt(ctx, f.b.accountID(), f.item.ID, dest, off, h.reader.ReadAt)
	} else {
		n, err = h.reader.ReadAt(dest, off)
	}
	if n > 0 {
		return fuse.ReadResultData(dest[:n]), 0
	}
	if err == io.EOF {
		return fuse.ReadResultData(nil), 0
	}
	if err != nil {
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(nil), 0
}

type remoteHandle struct {
	reader *playback.RemoteReader
}

func (h *remoteHandle) Release(_ context.Context) syscall.Errno {
	if h == nil || h.reader == nil {
		return 0
	}
	_ = h.reader.Close()
	h.reader = nil
	return 0
}

func fillDirAttr(out *fuse.Attr, b *backend, item domain.FileItem) {
	out.Mode = b.mount.DirMode & 0o7777
	out.Nlink = 2
	out.Uid = b.mount.UID
	out.Gid = b.mount.GID
	if !item.ModTime.IsZero() {
		sec := uint64(item.ModTime.Unix())
		out.Mtime = sec
		out.Atime = sec
		out.Ctime = sec
	} else {
		sec := uint64(time.Now().Unix())
		out.Mtime = sec
		out.Atime = sec
		out.Ctime = sec
	}
}

func fillFileAttr(out *fuse.Attr, b *backend, item domain.FileItem) {
	out.Mode = b.mount.FileMode & 0o7777
	out.Nlink = 1
	out.Uid = b.mount.UID
	out.Gid = b.mount.GID
	out.Size = uint64(item.Size)
	if !item.ModTime.IsZero() {
		sec := uint64(item.ModTime.Unix())
		out.Mtime = sec
		out.Atime = sec
		out.Ctime = sec
	}
	const bs = 4096
	out.Blksize = bs
	if item.Size > 0 {
		out.Blocks = (uint64(item.Size) + bs - 1) / bs
	}
}

func fillEntryAttr(out *fuse.EntryOut, b *backend, item domain.FileItem) {
	if item.IsDir {
		fillDirAttr(&out.Attr, b, item)
	} else {
		fillFileAttr(&out.Attr, b, item)
	}
}

func errnoFor(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	if errors.Is(err, syscall.ENOSPC) {
		return syscall.ENOSPC
	}
	if errors.Is(err, syscall.EDQUOT) {
		return syscall.EDQUOT
	}
	if errors.Is(err, syscall.EFBIG) {
		return syscall.EFBIG
	}
	if ae, ok := domain.AsAppError(err); ok {
		switch ae.Code {
		case domain.CodeNotFound:
			return syscall.ENOENT
		case domain.CodePermissionDenied:
			return syscall.EACCES
		case domain.CodeValidation:
			return syscall.EINVAL
		}
	}
	return syscall.EIO
}
