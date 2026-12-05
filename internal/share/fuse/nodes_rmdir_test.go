//go:build fuse

package fuse

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"litepan/internal/core/driverexec"
	"litepan/internal/domain"
	"litepan/internal/driver"
	"litepan/internal/file"
)

type rmdirDriver struct {
	lists   map[string][]domain.FileItem
	listErr error
	deleted []string
}

func (d *rmdirDriver) Config() driver.Config      { return driver.Config{Name: "rmdir-test"} }
func (d *rmdirDriver) GetAddition() any           { return struct{}{} }
func (d *rmdirDriver) Init(context.Context) error { return nil }
func (d *rmdirDriver) Drop(context.Context) error { return nil }
func (d *rmdirDriver) Ping(context.Context) error { return nil }

func (d *rmdirDriver) ListFiles(_ context.Context, parentID string) ([]domain.FileItem, error) {
	if d.listErr != nil {
		return nil, d.listErr
	}
	return d.lists[parentID], nil
}

func (d *rmdirDriver) DeleteFiles(_ context.Context, fileIDs []string) error {
	d.deleted = append(d.deleted, fileIDs...)
	return nil
}

type rmdirProvider struct{ drv driver.Driver }

func (p rmdirProvider) Get(context.Context, int64) (driver.Driver, error) { return p.drv, nil }

func newRmdirTestDir(t *testing.T, drv *rmdirDriver) *cloudDir {
	t.Helper()
	svc := file.NewService(driverexec.New(rmdirProvider{drv: drv}, nil), nil, nil, nil, nil, nil)
	// 父目录（调用 rmdir 的那一层），子目录 probe 通过网盘列表解析。
	return &cloudDir{
		b:    &backend{deps: Deps{Files: svc}, mount: &domain.FuseMount{AccountID: 1}},
		item: domain.FileItem{ID: "parent", Name: "JAV", IsDir: true},
	}
}

// rmdir 非空目录必须返回 ENOTEMPTY，且绝不能调用驱动的 DeleteFiles：
// 驱动侧会把目录整体移入回收站，mdc-ng 的 fs_guard 正是靠这个返回值判断挂载安全。
func TestRmdirRejectsNonEmptyDir(t *testing.T) {
	drv := &rmdirDriver{lists: map[string][]domain.FileItem{
		"parent": {{ID: "probe", Name: "probe", IsDir: true}},
		"probe":  {{ID: "sentinel", Name: "sentinel.tmp"}},
	}}
	dir := newRmdirTestDir(t, drv)

	if errno := dir.Rmdir(context.Background(), "probe"); errno != syscall.ENOTEMPTY {
		t.Fatalf("非空目录 rmdir 应返回 ENOTEMPTY，实际 %v", errno)
	}
	if len(drv.deleted) != 0 {
		t.Fatalf("非空目录不应触发删除，实际删除 %v", drv.deleted)
	}
}

func TestRmdirDeletesEmptyDir(t *testing.T) {
	drv := &rmdirDriver{lists: map[string][]domain.FileItem{
		"parent": {{ID: "probe", Name: "probe", IsDir: true}},
	}}
	dir := newRmdirTestDir(t, drv)

	if errno := dir.Rmdir(context.Background(), "probe"); errno != 0 {
		t.Fatalf("空目录 rmdir 应成功，实际 %v", errno)
	}
	if len(drv.deleted) != 1 || drv.deleted[0] != "probe" {
		t.Fatalf("空目录应删除 probe，实际 %v", drv.deleted)
	}
}

// 列表失败不等于目录为空，必须保守拒绝删除。
func TestRmdirDoesNotDeleteWhenListFails(t *testing.T) {
	drv := &rmdirDriver{
		lists:   map[string][]domain.FileItem{"parent": {{ID: "probe", Name: "probe", IsDir: true}}},
		listErr: errors.New("list failed"),
	}
	dir := newRmdirTestDir(t, drv)

	if errno := dir.Rmdir(context.Background(), "probe"); errno == 0 {
		t.Fatal("列表失败时 rmdir 不应成功")
	}
	if len(drv.deleted) != 0 {
		t.Fatalf("列表失败时不应触发删除，实际删除 %v", drv.deleted)
	}
}

func TestRmdirRejectsFile(t *testing.T) {
	drv := &rmdirDriver{lists: map[string][]domain.FileItem{
		"parent": {{ID: "movie", Name: "movie.mp4"}},
	}}
	dir := newRmdirTestDir(t, drv)

	if errno := dir.Rmdir(context.Background(), "movie.mp4"); errno != syscall.ENOTDIR {
		t.Fatalf("对文件 rmdir 应返回 ENOTDIR，实际 %v", errno)
	}
	if len(drv.deleted) != 0 {
		t.Fatalf("不应触发删除，实际删除 %v", drv.deleted)
	}
}
