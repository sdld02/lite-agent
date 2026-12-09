package task

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// readTaskFile 直接读取任务 JSON 落盘内容，用于断言文件没有被破坏。
func readTaskFile(t *testing.T, basePath, listID, taskID string) []byte {
	t.Helper()
	p := filepath.Join(basePath, sanitizePathComponent(listID), sanitizePathComponent(taskID)+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读取任务文件失败: %v", err)
	}
	return data
}

// TestUpdateDoesNotSelfLock 是核心回归测试。
//
// 背景：Update 曾用任务 JSON 文件本身当锁文件（newFileLock(s.taskPath(...))）。
// Windows 的 LockFileEx 是真正的字节区间锁，会阻止「其他句柄」读写被锁区域，
// 于是紧接着的 s.Get()（os.ReadFile）与写入（os.WriteFile）全部报
// ERROR_LOCK_VIOLATION —— 表现为 task_update 永远失败。
//
// 更严重的是 os.WriteFile 带 O_TRUNC，即使写失败文件也已被截断，
// 一次 Update 就能把任务内容清空。
func TestUpdateDoesNotSelfLock(t *testing.T) {
	dir := t.TempDir()
	s := NewFileTaskStore(dir)
	const listID = "list1"

	id, err := s.Create(listID, Task{Subject: "原始标题", Status: StatusPending})
	if err != nil {
		t.Fatalf("Create 失败: %v", err)
	}

	updated, err := s.Update(listID, id, map[string]interface{}{
		"subject": "新标题",
		"status":  "in_progress",
	})
	if err != nil {
		t.Fatalf("Update 失败（锁住数据文件会造成自锁）: %v", err)
	}
	if updated == nil {
		t.Fatal("Update 返回 nil，任务应存在")
	}
	if updated.Subject != "新标题" {
		t.Errorf("subject 未更新: got %q", updated.Subject)
	}
	if updated.Status != StatusInProgress {
		t.Errorf("status 未更新: got %q", updated.Status)
	}

	// 关键断言：落盘文件不能被截断成空
	data := readTaskFile(t, dir, listID, id)
	if len(data) == 0 {
		t.Fatal("任务文件被截断成空 —— O_TRUNC 在持锁写入失败时破坏了数据")
	}
	var got Task
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("任务文件已损坏，无法解析: %v\n内容: %q", err, string(data))
	}
	if got.Subject != "新标题" {
		t.Errorf("落盘内容与返回值不一致: got subject=%q", got.Subject)
	}
	if got.ID != id {
		t.Errorf("任务 ID 被破坏: got %q want %q", got.ID, id)
	}
}

// TestRepeatedUpdate 连续更新后文件必须始终可解析 —— 单次成功不代表没有
// 累积性破坏（例如每次截断后又被重写，长度看似正常但内容已错位）。
func TestRepeatedUpdate(t *testing.T) {
	dir := t.TempDir()
	s := NewFileTaskStore(dir)
	const listID = "list1"

	id, err := s.Create(listID, Task{Subject: "v0", Status: StatusPending})
	if err != nil {
		t.Fatalf("Create 失败: %v", err)
	}

	for i := 1; i <= 5; i++ {
		want := fmt.Sprintf("v%d", i)
		got, err := s.Update(listID, id, map[string]interface{}{"subject": want})
		if err != nil {
			t.Fatalf("第 %d 次 Update 失败: %v", i, err)
		}
		if got == nil || got.Subject != want {
			t.Fatalf("第 %d 次 Update 结果错误: %+v", i, got)
		}
		var parsed Task
		if err := json.Unmarshal(readTaskFile(t, dir, listID, id), &parsed); err != nil {
			t.Fatalf("第 %d 次 Update 后文件损坏: %v", i, err)
		}
	}
}

// TestConcurrentUpdates 并发更新不得报错，且最终文件仍然完整。
func TestConcurrentUpdates(t *testing.T) {
	dir := t.TempDir()
	s := NewFileTaskStore(dir)
	const listID = "list1"

	id, err := s.Create(listID, Task{Subject: "init", Status: StatusPending})
	if err != nil {
		t.Fatalf("Create 失败: %v", err)
	}

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			if _, err := s.Update(listID, id, map[string]interface{}{
				"subject": fmt.Sprintf("concurrent-%d", k),
			}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("并发 Update 失败: %v", err)
	}

	var parsed Task
	if err := json.Unmarshal(readTaskFile(t, dir, listID, id), &parsed); err != nil {
		t.Fatalf("并发更新后文件损坏: %v", err)
	}
	if parsed.ID != id {
		t.Errorf("并发更新后 ID 被破坏: got %q want %q", parsed.ID, id)
	}
}

// TestCreateUpdateDeleteShareSameLock Update 与 Create/Delete 现在锁同一把
// 目录级锁，因此顺序执行时不应互相干扰或残留锁。
func TestCreateUpdateDeleteShareSameLock(t *testing.T) {
	dir := t.TempDir()
	s := NewFileTaskStore(dir)
	const listID = "list1"

	for i := 0; i < 3; i++ {
		id, err := s.Create(listID, Task{Subject: "t", Status: StatusPending})
		if err != nil {
			t.Fatalf("Create 失败: %v", err)
		}
		if _, err := s.Update(listID, id, map[string]interface{}{"status": "completed"}); err != nil {
			t.Fatalf("Update 失败: %v", err)
		}
		if err := s.Delete(listID, id); err != nil {
			t.Fatalf("Delete 失败: %v", err)
		}
	}

	// 反复加解锁后，锁文件必须仍可正常获取（不能有残留锁）
	l, err := newFileLock(s.lockPath(listID))
	if err != nil {
		t.Fatalf("打开锁文件失败: %v", err)
	}
	defer l.Close()
	if err := l.Lock(); err != nil {
		t.Fatalf("前序操作结束后仍拿不到锁，说明有锁泄漏: %v", err)
	}
	_ = l.Unlock()
}

// TestLockCloseIsIdempotent Close 重复调用必须安全 —— Unlock 内部会调用它，
// 调用方在 Lock 失败时也会调用，重复释放不能让程序崩溃。
func TestLockCloseIsIdempotent(t *testing.T) {
	l, err := newFileLock(filepath.Join(t.TempDir(), "x.lock"))
	if err != nil {
		t.Fatalf("newFileLock 失败: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Errorf("首次 Close 返回错误: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Errorf("重复 Close 应返回 nil，实际: %v", err)
	}
	if err := l.Unlock(); err != nil {
		t.Errorf("Close 之后 Unlock 应返回 nil，实际: %v", err)
	}
	if err := l.Lock(); err == nil {
		t.Error("Close 之后 Lock 应当报错（句柄已释放）")
		_ = l.Unlock()
	}
}
