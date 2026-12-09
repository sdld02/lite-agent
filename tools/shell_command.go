package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"lite-agent/tools/task"
)

// ==================== 常量 ====================

const (
	// maxConcurrentJobs 同时处于运行状态的任务上限。
	// 超出后直接拒绝而不是静默排队 —— 静默排队会让模型误以为命令正在执行。
	maxConcurrentJobs = 16
	// jobTTL 已完成任务的文件保留时长，超时后由 cleanup 清理。
	jobTTL = 60 * time.Minute
	// maxRecentJobs 内存中保留的已完成任务数量上限。
	maxRecentJobs = 50
	// maxAdoptJobs 启动时最多认领的孤儿任务数量。
	maxAdoptJobs = 20
	// cleanupInterval 两次自动清理之间的最小间隔。
	// 清理本身不重，但需要遍历任务目录，限流避免高频 Start 时的无谓开销。
	cleanupInterval = 5 * time.Minute

	// killGracePeriod 发出 SIGTERM 后等待进程自行退出的宽限期。
	// shell_job kill 是同步返回的，宽限期直接等于用户的等待时长：
	// 太长会让一次 kill 卡住好几秒（忽略 SIGTERM 的进程尤其明显），
	// 太短则正常进程来不及清理临时文件，所以取中间的 2s。
	killGracePeriod = 2 * time.Second
	// killHardWait 发出 SIGKILL 后等待进程消失的上限。
	// SIGKILL 不可捕获，进程必定立即结束，这里只需等 waitpid 回报。
	killHardWait = time.Second

	// residualReapWindow 允许回收「命令遗留后台进程」的时间窗口。
	// 超出这个窗口就不再碰原进程组：pid 可能已经被系统复用给无关进程，
	// 再发信号就是在杀别人的进程了。
	residualReapWindow = 30 * time.Minute

	// residualReapDelay 任务自然结束后，等待多久再检查是否有残留进程。
	// 留出这段窗口有两个用处：绝大多数命令的后台子进程会在父 shell 退出后
	// 自行结束，等一等能省掉无谓的信号；同时调用方仍有机会先用
	// shell_job kill 处理（那条路径会给出更明确的提示）。
	residualReapDelay = 1500 * time.Millisecond
	// residualReapGrace 回收残留时，SIGTERM 之后升级到 SIGKILL 的宽限期。
	residualReapGrace = time.Second
)

// ==================== Job 状态 ====================

// JobStatus 任务状态。
//
// 只有三态。特别注意：「转入后台」不是状态，它只是某一次 shell 调用提前返回的
// 原因；处于后台的 job 状态仍然是 JobRunning。
type JobStatus string

const (
	JobRunning JobStatus = "running"
	JobExited  JobStatus = "exited" // 正常退出，ExitCode 有效
	JobKilled  JobStatus = "killed" // 被终止，Signal 有效
)

// Job 表示一次 shell 执行的完整生命周期。
//
// 输出不保存在内存里，而是直接由子进程写入 OutPath / ErrPath 文件。这样：
//   - agent 进程重启后输出不丢（写端 fd 由子进程持有）；
//   - 增量读取天然可用（按文件 offset 读）；
//   - 不会出现当前实现里后台任务 buffer 无限增长的内存泄漏。
type Job struct {
	mu sync.RWMutex

	ID string
	// Owner 是任务所属会话（server 模式下为 session ID），用于多连接隔离。
	// 空字符串表示未归属，仅出现在历史遗留数据中。
	Owner     string
	Command   string
	Cwd       string
	Pid       int
	Status    JobStatus
	ExitCode  int
	Signal    string
	StartedAt time.Time
	EndedAt   time.Time

	OutPath  string
	ErrPath  string
	ExitPath string

	cmd  *exec.Cmd     // 仅当前 agent 进程创建的 job 有值；孤儿认领的 job 为 nil
	done chan struct{} // 结束（exited/killed）时关闭

	// killRequested 记录「我们主动发过终止信号」。
	// 只有它能区分「被杀」与「自己失败退出」：Windows 上 taskkill /F 终端
	// 只能体现为一个退出码（通常是 1），与业务代码自己的错误退出码完全同形，
	// 无法从 cmd.Wait() 里分辨。
	killRequested bool
}

// JobSnapshot 是 Job 的无锁快照，用于跨 goroutine 读取。
type JobSnapshot struct {
	ID        string
	Owner     string
	Command   string
	Cwd       string
	Pid       int
	Status    JobStatus
	ExitCode  int
	Signal    string
	StartedAt time.Time
	EndedAt   time.Time
	Duration  time.Duration
	OutSize   int64
	ErrSize   int64
	OutPath   string
	ErrPath   string
	Adopted   bool // 是否为 agent 重启后认领的孤儿任务
}

// Done 返回一个在 job 结束时关闭的 channel。
func (j *Job) Done() <-chan struct{} { return j.done }

// Snapshot 返回当前状态快照。
func (j *Job) Snapshot() JobSnapshot {
	j.mu.RLock()
	s := JobSnapshot{
		ID:        j.ID,
		Owner:     j.Owner,
		Command:   j.Command,
		Cwd:       j.Cwd,
		Pid:       j.Pid,
		Status:    j.Status,
		ExitCode:  j.ExitCode,
		Signal:    j.Signal,
		StartedAt: j.StartedAt,
		EndedAt:   j.EndedAt,
		OutPath:   j.OutPath,
		ErrPath:   j.ErrPath,
		Adopted:   j.cmd == nil,
	}
	j.mu.RUnlock()

	if !s.EndedAt.IsZero() {
		s.Duration = s.EndedAt.Sub(s.StartedAt)
	} else {
		s.Duration = time.Since(s.StartedAt)
	}
	s.OutSize = fileSize(s.OutPath)
	s.ErrSize = fileSize(s.ErrPath)
	return s
}

// finish 在子进程结束后更新状态。werr 来自 cmd.Wait()。
//
// 退出码有两个来源，优先级如下：
//  1. ExitPath 文件 —— wrapCommand 注入的收尾语句写入的真实 $?；
//  2. werr —— 仅用于 exit/exec 提前终止（收尾语句未执行）或进程被信号杀死。
//
// 不能直接采信 werr：收尾语句是整段 script 的最后一条命令，它成功执行会把
// shell 进程的退出码重置为 0，于是 `false`、命令不存在、`sh -c 'exit 7'`
// 这类失败全都会被报告成 exit=0，把失败伪装成成功。
func (j *Job) finish(werr error) {
	status, code, signal := exitInfo(werr)

	// 先确定这次结束是否由我们的终止信号导致。置位必须发生在信号发出【之前】，
	// 否则进程可能在两者之间就结束，finish 会把它错记成自然退出。
	j.mu.Lock()
	if j.Status != JobRunning {
		j.mu.Unlock()
		return
	}
	killedByUs := j.killRequested
	j.mu.Unlock()

	// ExitPath 在 Job 构造后不再变更，无需加锁。
	hasExitCode := false
	if status == JobExited {
		if ec, ok := readExitFile(j.ExitPath); ok {
			code, hasExitCode = ec, true
		} else if !killedByUs {
			// exit / exec 会跳过收尾语句，此时把 werr 的退出码补写进文件，
			// 保证 agent 重启后被 recover 认领时能还原真实值，
			// 而不是因为文件缺失被误判成 killed。
			//
			// 被我们终止时不写：这类进程本来就没跑完收尾语句，把
			// kill 产生的退出码固化下来，只会让重启后的 recover
			// 把它当正常退出（exit=1），把终止伪装成业务失败。
			_ = os.WriteFile(j.ExitPath, []byte(strconv.Itoa(code)), 0o644)
			hasExitCode = true
		}
	}

	// 主动终止且命令没留下收尾记录 → 如实报 killed。
	// 没有这一支，Windows 上每次 kill 都会被展示成
	// 「任务在终止前已自然结束（exit=1）」。
	if killedByUs && status == JobExited && !hasExitCode {
		status = JobKilled
		code = -1
		if signal == "" {
			signal = "terminated"
		}
	}

	j.mu.Lock()
	if j.Status != JobRunning {
		j.mu.Unlock()
		return
	}
	j.Status, j.ExitCode, j.Signal = status, code, signal
	j.EndedAt = time.Now()
	j.mu.Unlock()

	j.persistMeta()
	close(j.done)

	// 命令正常退出却留下后台子进程（`svc & echo ok`、`nohup ... &` 后 shell
	// 立刻返回）时，这些进程还留在 job 的进程组里，却不再属于任何 job：
	// shell_job 看不到它们，reapResidualGroup 也只有在用户主动 kill 时才会
	// 被调用。不在这里兜底，它们就会变成 PPID=1 的孤儿永久残留。
	//
	// 只处理 JobExited：被 kill 的路径已经清理过整个进程组。
	if status == JobExited {
		scheduleResidualReap(j)
	}
}

// finishAdopted 用于孤儿任务：进程已消失但拿不到 Wait 结果，
// 只能从 .exit 文件读退出码。
func (j *Job) finishAdopted() {
	j.mu.Lock()
	if j.Status != JobRunning {
		j.mu.Unlock()
		return
	}
	j.EndedAt = time.Now()
	if code, ok := readExitFile(j.ExitPath); ok {
		j.Status, j.ExitCode = JobExited, code
	} else {
		// 进程消失了但没有退出码记录：无法区分正常退出还是被杀
		j.Status, j.ExitCode = JobKilled, -1
	}
	j.mu.Unlock()

	j.persistMeta()
	close(j.done)
}

// ==================== 元数据落盘 ====================

type jobMeta struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner,omitempty"`
	Command   string    `json:"command"`
	Cwd       string    `json:"cwd,omitempty"`
	Pid       int       `json:"pid"`
	Status    JobStatus `json:"status"`
	ExitCode  int       `json:"exit_code"`
	Signal    string    `json:"signal,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
	OutPath   string    `json:"out_path"`
	ErrPath   string    `json:"err_path"`
	ExitPath  string    `json:"exit_path"`
}

func (j *Job) persistMeta() {
	j.mu.RLock()
	m := jobMeta{
		ID:        j.ID,
		Owner:     j.Owner,
		Command:   j.Command,
		Cwd:       j.Cwd,
		Pid:       j.Pid,
		Status:    j.Status,
		ExitCode:  j.ExitCode,
		Signal:    j.Signal,
		StartedAt: j.StartedAt,
		EndedAt:   j.EndedAt,
		OutPath:   j.OutPath,
		ErrPath:   j.ErrPath,
		ExitPath:  j.ExitPath,
	}
	j.mu.RUnlock()

	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	// 原子写：先写临时文件再 rename，避免 agent 重启时读到半个 JSON
	tmp := filepath.Join(jobsDir(), j.ID+".json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(jobsDir(), j.ID+".json"))
}

// ==================== 注册表 ====================

type jobRegistry struct {
	mu   sync.RWMutex
	jobs map[string]*Job

	// reserved 记录「已通过上限检查、正在启动中」的任务数。
	// 它与运行中的任务数一起参与上限计算，避免并发调用同时通过检查
	// 而突破 maxConcurrentJobs。
	reserved int

	// lastCleanup 上次触发清理的时间，用于限流（由 mu 保护）。
	lastCleanup time.Time

	initOnce sync.Once
}

var jobs = &jobRegistry{jobs: make(map[string]*Job)}

// StartSpec 描述一次要启动的命令。
type StartSpec struct {
	Command string
	Cwd     string
	Env     []string
	// Owner 任务所属会话，用于 shell_job 的可见性隔离。
	Owner string
}

// Start 启动一个 job 并立即返回句柄（不等待完成）。
func (r *jobRegistry) Start(spec StartSpec) (*Job, error) {
	r.initOnce.Do(r.recover)
	r.maybeCleanup()

	r.mu.Lock()
	if r.activeCountLocked() >= maxConcurrentJobs {
		r.mu.Unlock()
		return nil, fmt.Errorf("并发任务已达上限 %d，请先终止或等待完成（shell_job action=list 查看）", maxConcurrentJobs)
	}
	id := r.allocIDLocked()
	r.reserved++
	r.mu.Unlock()

	// 未成功注册到 registry 时必须归还占位，否则限额会被永久占用
	committed := false
	defer func() {
		if !committed {
			r.mu.Lock()
			r.reserved--
			r.mu.Unlock()
		}
	}()

	dir := jobsDir()
	j := &Job{
		ID:        id,
		Owner:     spec.Owner,
		Command:   spec.Command,
		Cwd:       spec.Cwd,
		Status:    JobRunning,
		ExitCode:  -1,
		StartedAt: time.Now(),
		OutPath:   filepath.Join(dir, id+".out"),
		ErrPath:   filepath.Join(dir, id+".err"),
		ExitPath:  filepath.Join(dir, id+".exit"),
		done:      make(chan struct{}),
	}

	outFile, err := os.Create(j.OutPath)
	if err != nil {
		return nil, fmt.Errorf("创建输出文件失败: %w", err)
	}
	errFile, err := os.Create(j.ErrPath)
	if err != nil {
		outFile.Close()
		os.Remove(j.OutPath)
		return nil, fmt.Errorf("创建错误输出文件失败: %w", err)
	}

	cmd := exec.Command(shellPath(), shellArgs(wrapCommand(spec.Command, j.ExitPath))...)
	cmd.Dir = spec.Cwd
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	// Stdin 置 nil：交互式命令会立即失败而不是永久阻塞等待输入
	cmd.Stdin = nil
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	setDetach(cmd)

	if err := cmd.Start(); err != nil {
		outFile.Close()
		errFile.Close()
		os.Remove(j.OutPath)
		os.Remove(j.ErrPath)
		return nil, fmt.Errorf("启动命令失败: %w", err)
	}

	// 父进程侧的写端副本必须立刻关闭，否则每个 job 泄漏 2 个 fd
	outFile.Close()
	errFile.Close()

	j.cmd = cmd
	j.Pid = cmd.Process.Pid
	j.persistMeta()

	r.mu.Lock()
	r.jobs[id] = j
	r.reserved--
	r.mu.Unlock()
	committed = true

	// 必须消费 cmd.Wait()，否则子进程退出后变僵尸进程
	go func() {
		werr := cmd.Wait()
		j.finish(werr)
	}()

	return j, nil
}

// activeCountLocked 统计当前占用的并发额度（运行中 + 启动中）。
// 调用方需持有锁。该函数不触碰文件系统，避免在锁内做 IO。
func (r *jobRegistry) activeCountLocked() int {
	n := r.reserved
	for _, j := range r.jobs {
		// 孤儿任务（上次 agent 运行遗留）不受本进程控制，
		// 计入额度只会白白挤掉新任务，因此跳过。
		if j.cmd == nil {
			continue
		}
		if j.statusFast() == JobRunning {
			n++
		}
	}
	return n
}

// statusFast 只读状态，不做文件 stat（与 Snapshot 的区别）。
func (j *Job) statusFast() JobStatus {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.Status
}

// stateFast 读取状态与结束时间，不做文件 stat。
func (j *Job) stateFast() (JobStatus, time.Time) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.Status, j.EndedAt
}

// allocIDLocked 分配一个不与内存/磁盘冲突的 job id。调用方必须持有写锁。
func (r *jobRegistry) allocIDLocked() string {
	for i := 0; i < 16; i++ {
		id := randomJobID()
		if _, exists := r.jobs[id]; exists {
			continue
		}
		if _, err := os.Stat(filepath.Join(jobsDir(), id+".json")); os.IsNotExist(err) {
			return id
		}
	}
	// 极端情况下退化为纳秒时间戳，保证唯一性
	return "j" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func (r *jobRegistry) get(id string) *Job {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.jobs[id]
}

// getOwned 按归属查找任务。owner 为空表示不校验（内部/管理员视角）。
// 归属不匹配时返回 nil，而不是报错——避免其余会话探测到其他会话的任务存在。
func (r *jobRegistry) getOwned(id, owner string) *Job {
	j := r.get(id)
	if j == nil {
		return nil
	}
	if owner == "" {
		return j
	}
	j.mu.RLock()
	jobOwner := j.Owner
	j.mu.RUnlock()
	if jobOwner != owner {
		return nil
	}
	return j
}

// ownerFast 只读归属，不做文件 stat。
func (j *Job) ownerFast() string {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.Owner
}

// List 返回指定归属的所有已知任务，运行中的排在前面。
// owner 为空表示不过滤（内部/管理员视角）。
func (r *jobRegistry) List(owner string) []JobSnapshot {
	r.initOnce.Do(r.recover)

	// 锁内只收集指针，Snapshot 里的 stat/文件大小等 IO 放到锁外做，
	// 避免 list 期间长期占用读锁而阻塞 Start（Start 需要写锁）。
	r.mu.RLock()
	targets := make([]*Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		targets = append(targets, j)
	}
	r.mu.RUnlock()

	snaps := make([]JobSnapshot, 0, len(targets))
	for _, j := range targets {
		if owner != "" && j.ownerFast() != owner {
			continue
		}
		snaps = append(snaps, j.Snapshot())
	}

	sortJobSnapshots(snaps)
	return snaps
}

// errJobAlreadyKilled 表示任务在本次调用之前就已处于 killed 状态，
// 本次 Kill 没有发送任何信号。调用方据此把「刚刚终止了它」与「它早就没了」
// 区分开 —— 后者若当成成功返回，会把历史上的那次终止过程重放一遍。
var errJobAlreadyKilled = errors.New("任务早已终止")

// Kill 终止任务：先 SIGTERM，等待宽限期后再 SIGKILL。
// owner 为空表示不校验归属。返回最终状态，调用方应如实展示 ——
// 不要在这里假定"已经杀掉了"。
func (r *jobRegistry) Kill(id, owner string) (JobSnapshot, error) {
	j := r.getOwned(id, owner)
	if j == nil {
		return JobSnapshot{}, fmt.Errorf("任务 %q 不存在（可用 shell_job action=list 查看）", id)
	}

	snap := j.Snapshot()
	switch snap.Status {
	case JobExited:
		return snap, fmt.Errorf("任务 %q 已结束（exit=%d），无需终止", id, snap.ExitCode)
	case JobKilled:
		sig := snap.Signal
		if sig == "" {
			sig = "未知信号"
		}
		when := "此前"
		if !snap.EndedAt.IsZero() {
			when = humanDuration(time.Since(snap.EndedAt)) + " 前"
		}
		return snap, fmt.Errorf("%w（%s，%s），本次未重复终止", errJobAlreadyKilled, sig, when)
	}

	if snap.Adopted {
		// 孤儿任务（上次 agent 运行遗留，没有可校验的进程句柄）：磁盘上的 pid
		// 可能已被系统复用给无关进程，对它发信号等于误杀整个无关进程组
		// —— 极端情况下包括 agent 自己。宁可拒绝，也不冒这个风险。
		return snap, fmt.Errorf("任务 %q 由上次 agent 运行启动，无法安全终止"+
			"（pid=%d 可能已被系统复用）。如需清理请按进程名使用系统工具", id, snap.Pid)
	}

	// 先登记「这次终止由我们发起」，再发信号：顺序不能反，
	// 否则进程可能在信号发出后、置位前就结束，finish 会把它记成自然退出。
	j.mu.Lock()
	j.killRequested = true
	j.mu.Unlock()

	if killNeedsGrace() {
		// 第一段：SIGTERM，给进程清理临时文件、刷盘的机会
		_ = killProcessGroup(snap.Pid, false)
		if r.waitDone(j, killGracePeriod) {
			return j.Snapshot(), nil
		}
	}

	// 第二段：强制终止。Windows 直接走这里——taskkill 不带 /F 只是发 WM_CLOSE，
	// 控制台程序收不到，等宽限期纯属浪费调用方的 2 秒。
	_ = killProcessGroup(snap.Pid, true)
	r.waitDone(j, killHardWait)

	return j.Snapshot(), nil
}

// waitDone 等待 job 结束或超时，返回是否已结束。
func (r *jobRegistry) waitDone(j *Job, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-j.done:
		return true
	case <-timer.C:
		return false
	}
}

// maybeCleanup 在 Start 路径上触发低频清理。
//
// 不能只依赖 shell_job action=list：模型完全可能整场会话都不调 list，
// 那样过期任务的文件就会一直堆在磁盘上。
func (r *jobRegistry) maybeCleanup() {
	r.mu.Lock()
	if time.Since(r.lastCleanup) < cleanupInterval {
		r.mu.Unlock()
		return
	}
	r.lastCleanup = time.Now()
	r.mu.Unlock()

	// cleanup 内部自己加锁，必须在这里（锁外）调用。
	r.cleanup()
}

// cleanup 清理已完成且超过 TTL 的任务，并在内存中裁剪已结束任务数量。
// 文件删除一律放在锁外执行，避免磁盘 IO 阻塞其他任务的查询/启动。
func (r *jobRegistry) cleanup() {
	cutoff := time.Now().Add(-jobTTL)

	var expired []string
	var finished []*Job

	r.mu.Lock()
	for id, j := range r.jobs {
		st, ended := j.stateFast()
		if st == JobRunning {
			continue
		}
		if ended.Before(cutoff) {
			expired = append(expired, id)
			delete(r.jobs, id)
			continue
		}
		finished = append(finished, j)
	}
	// 超出 maxRecentJobs 的部分，淘汰最旧的
	if len(finished) > maxRecentJobs {
		sortJobPtrsByStart(finished)
		for _, j := range finished[:len(finished)-maxRecentJobs] {
			expired = append(expired, j.ID)
			delete(r.jobs, j.ID)
		}
	}
	r.mu.Unlock()

	for _, id := range expired {
		removeJobFiles(id)
	}
}

// reapResidualGroup 清理命令遗留的后台进程组，返回是否真的清理了。
//
// 场景：命令里用 `nohup ... &` / `disown` 启动后台进程后 shell 立刻退出，
// job 状态变成 exited，而那些后台进程仍留在原进程组里。它们不再属于任何
// job，shell_job 永远碰不到，不主动回收就只能永久残留。
//
// 顶着 pid 复用的风险，因此做了四重限制：
//  1. 只处理本进程创建的 job（孤儿任务的 pid 没有可信度）；
//  2. 只处理近期结束的 job（超出窗口后 pid 可能已被复用）；
//  3. pid 不能是 0/1，也不能是 agent 自己；
//  4. 先探测进程组是否真的还有存活成员，没有就不发信号。
func reapResidualGroup(snap JobSnapshot) bool {
	if snap.Adopted || snap.Pid <= 1 || snap.Pid == os.Getpid() {
		return false
	}
	if snap.EndedAt.IsZero() || time.Since(snap.EndedAt) > residualReapWindow {
		return false
	}
	if !processGroupAlive(snap.Pid) {
		return false
	}
	if err := killProcessGroup(snap.Pid, true); err != nil {
		return false
	}
	return true
}

// scheduleResidualReap 在任务自然结束后异步回收其进程组的残留成员。
//
// 与 reapResidualGroup 的分工：后者用于「用户主动 kill 一个已结束的任务」，
// 属于按需清理；本函数在每次正常退出时兜底，覆盖「模型压根不调 kill」的
// 主路径 —— 否则残留进程只能等下次人工发现。
//
// 必须异步：finish 跑在 cmd.Wait() 的 goroutine 上，同步等待会让 Wait
// 迟迟不返回，进而拖住 done channel，所有等待该 job 的调用方一起被卡住。
func scheduleResidualReap(j *Job) {
	snap := j.Snapshot()

	// 孤儿任务（上次 agent 运行遗留）的 pid 没有可信度，一律不碰；
	// 0/1 和 agent 自身也绝不能作为信号目标。
	if snap.Adopted || snap.Pid <= 1 || snap.Pid == os.Getpid() {
		return
	}

	go func() {
		time.Sleep(residualReapDelay)

		// pid 可能已被系统复用：超出窗口期就不再发信号，避免误杀无关进程
		if snap.EndedAt.IsZero() || time.Since(snap.EndedAt) > residualReapWindow {
			return
		}
		if !processGroupAlive(snap.Pid) {
			return // 没有残留，绝大多数命令都走这条路径
		}

		// 先礼后兵：SIGTERM 给进程清理临时文件的机会，宽限期后再 SIGKILL
		_ = killProcessGroup(snap.Pid, false)
		time.Sleep(residualReapGrace)
		if processGroupAlive(snap.Pid) {
			_ = killProcessGroup(snap.Pid, true)
		}
	}()
}

// removeJobFiles 删除一个任务的所有落盘文件。
func removeJobFiles(id string) {
	dir := jobsDir()
	os.Remove(filepath.Join(dir, id+".out"))
	os.Remove(filepath.Join(dir, id+".err"))
	os.Remove(filepath.Join(dir, id+".exit"))
	os.Remove(filepath.Join(dir, id+".json"))
}

// recover 在首次使用时扫描任务目录，认领 agent 重启前遗留的运行中任务。
func (r *jobRegistry) recover() {
	dir := jobsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	cutoff := time.Now().Add(-jobTTL)
	var adoptedJobs, deadJobs []*Job
	var expired []string
	adoptedCount := 0

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var m jobMeta
		if err := json.Unmarshal(b, &m); err != nil || m.ID == "" {
			continue
		}
		if m.Status != JobRunning {
			// 已完成的任务：文件还在，直接恢复记录。
			// 不恢复的话，agent 重启前拿到的 job_id 在重启后就查不到了。
			//
			// 但超过 TTL 的不再恢复，顺手把文件删掉：cleanup 只会在
			// list / Start 时触发，若一直没人调用，目录会无限膨胀。
			ended := m.EndedAt
			if ended.IsZero() {
				ended = m.StartedAt
			}
			if !ended.IsZero() && ended.Before(cutoff) {
				expired = append(expired, m.ID)
				continue
			}
			if ended.IsZero() {
				ended = time.Now()
			}
			j := &Job{
				ID: m.ID, Owner: m.Owner, Command: m.Command, Cwd: m.Cwd, Pid: m.Pid,
				Status: m.Status, ExitCode: m.ExitCode, Signal: m.Signal,
				StartedAt: m.StartedAt, EndedAt: ended,
				OutPath: m.OutPath, ErrPath: m.ErrPath, ExitPath: m.ExitPath,
				done: make(chan struct{}),
			}
			close(j.done)
			deadJobs = append(deadJobs, j)
			continue
		}

		// 元数据字段可能缺失（旧版本写入），兜底到当前目录
		if m.OutPath == "" {
			m.OutPath = filepath.Join(dir, m.ID+".out")
		}
		if m.ErrPath == "" {
			m.ErrPath = filepath.Join(dir, m.ID+".err")
		}
		if m.ExitPath == "" {
			m.ExitPath = filepath.Join(dir, m.ID+".exit")
		}

		if !processAlive(m.Pid) || !isSessionLeader(m.Pid) {
			// 两种情况都说明原 job 已经结束：
			//  1. 进程已消失；
			//  2. pid 仍存活但已不是原来的 job —— job 由 setsid 启动，必然是
			//     自己的进程组组长（pgid == pid）；若该 pid 被系统复用给普通
			//     进程，pgid 通常不等于 pid，可据此识别出来。
			// 绝不能把第 2 种情况当成运行中任务认领，否则后续 Kill 会对着
			// 一个无关进程组发信号。
			j := &Job{
				ID: m.ID, Owner: m.Owner, Command: m.Command, Cwd: m.Cwd, Pid: m.Pid,
				StartedAt: m.StartedAt, EndedAt: time.Now(),
				OutPath: m.OutPath, ErrPath: m.ErrPath, ExitPath: m.ExitPath,
				done: make(chan struct{}),
			}
			if code, ok := readExitFile(m.ExitPath); ok {
				j.Status, j.ExitCode = JobExited, code
			} else {
				j.Status, j.ExitCode = JobKilled, -1
			}
			j.persistMeta()
			close(j.done)
			deadJobs = append(deadJobs, j)
			continue
		}

		if adoptedCount >= maxAdoptJobs {
			continue
		}
		adoptedCount++

		adoptedJobs = append(adoptedJobs, &Job{
			ID: m.ID, Owner: m.Owner, Command: m.Command, Cwd: m.Cwd, Pid: m.Pid,
			Status: JobRunning, ExitCode: -1,
			StartedAt: m.StartedAt,
			OutPath:   m.OutPath, ErrPath: m.ErrPath, ExitPath: m.ExitPath,
			done: make(chan struct{}),
		})
	}

	// 已结束的遗留任务只保留最近若干条，避免目录长期累积后内存与列表膨胀
	if len(deadJobs) > maxRecentJobs {
		sortJobPtrsByStart(deadJobs)
		// 被裁掉的那些必须连文件一起删掉：它们既不进内存、也没有任何工具
		// 入口能触达（shell_job output 会报「任务不存在」），不删就变成
		// 永远无法回收的孤儿文件。
		for _, j := range deadJobs[:len(deadJobs)-maxRecentJobs] {
			expired = append(expired, j.ID)
		}
		deadJobs = deadJobs[len(deadJobs)-maxRecentJobs:]
	}

	r.mu.Lock()
	for _, j := range deadJobs {
		r.jobs[j.ID] = j
	}
	for _, j := range adoptedJobs {
		r.jobs[j.ID] = j
	}
	r.mu.Unlock()

	// 锁外删除过期文件，避免占用 registry 锁
	for _, id := range expired {
		removeJobFiles(id)
	}

	// 孤儿任务没有 cmd 句柄可 Wait，改为轮询探活
	for _, j := range adoptedJobs {
		go adoptWatch(j)
	}
}

// adoptWatch 轮询孤儿任务的存活状态，进程消失后收尾。
func adoptWatch(j *Job) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if !processAlive(j.Pid) {
			j.finishAdopted()
			return
		}
	}
}

// ==================== 输出读取 ====================

// outputView 是一次输出读取的结果。
type outputView struct {
	Data       string
	Total      int64
	NextCursor int64
	// Mode 取值：
	//   full      —— 内容不多，全量返回
	//   head-tail —— 超过阈值，只返回首尾，中间省略（省略量见 Omitted）
	//   range     —— 增量片段
	//   eof       —— 增量读取时已到末尾，没有新增内容
	//   empty     —— 文件不存在或为空
	Mode string
	// Omitted 是 head-tail 模式下被省略的字节数。
	Omitted int64
	// FoldedLines 是被折叠的超长行数，0 表示没有任何一行被折叠。
	FoldedLines int
}

// readOutput 读取任务输出。
//
// cursor <= 0 时返回「整体视图」：内容不多就全给，超出阈值则 head + tail
// （尾部占比更大，因为命令的失败原因几乎总在末尾）。
// cursor > 0 时返回增量片段。
//
// 三层限制共同决定展示量，缺一不可：
//  1. 字节阈值（headBytes/tailBytes/maxBytes）封顶上下文开销；
//  2. 切割点对齐到行边界与字符边界，避免把一行或一个多字节字符切成两半；
//  3. 超长单行折叠（maxDisplayLineRunes）。否则一条 50KB 的单行输出会把整个
//     窗口占满，而里面通常是 base64、压缩 JSON、进度条这类低信息密度内容。
func readOutput(path string, cursor int64, headBytes, tailBytes, maxBytes int) (outputView, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return outputView{Mode: "empty"}, nil
		}
		return outputView{}, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return outputView{}, err
	}
	size := st.Size()
	if size == 0 {
		return outputView{Mode: "empty", NextCursor: 0}, nil
	}

	// 增量模式
	if cursor > 0 {
		if cursor >= size {
			// 明确告诉调用方「已经读到末尾」，而不是返回一个空片段让它猜
			return outputView{Mode: "eof", Total: size, NextCursor: size}, nil
		}
		// cursor 可能落在多字节字符中间（调用方手写或跨版本传递），
		// 回退到字符起点，否则片段会以续字节开头、渲染成乱码。
		cursor = alignCursorDown(f, cursor, size)
		if cursor >= size {
			return outputView{Mode: "eof", Total: size, NextCursor: size}, nil
		}

		n := int64(maxBytes)
		if cursor+n > size {
			n = size - cursor
		}
		buf := make([]byte, n)
		read, _ := f.ReadAt(buf, cursor)
		body := buf[:read]

		// 末尾若停在字符中间，把这些残字节留给下一次读取，而不是直接丢弃：
		// 丢弃会让 NextCursor 越过它们，那几个字节就永久丢失了。
		forward := int64(len(trimRuneTail(body)))
		if forward == 0 {
			forward = int64(read) // 整个窗口都是残字节（几乎不可能），整体前进避免死循环
		}
		data, folded := foldLongLines(string(body[:forward]), cursor+forward < size)
		return outputView{
			Data:        data,
			Total:       size,
			NextCursor:  cursor + forward,
			Mode:        "range",
			FoldedLines: folded,
		}, nil
	}

	// 整体视图：内容不多就全给
	if size <= int64(headBytes+tailBytes) {
		buf := make([]byte, size)
		read, _ := f.ReadAt(buf, 0)
		data, folded := foldLongLines(string(buf[:read]), false)
		return outputView{
			Data:        data,
			Total:       size,
			NextCursor:  size,
			Mode:        "full",
			FoldedLines: folded,
		}, nil
	}

	// head 段：截到最后一个换行，且只留前 outputHeadLines 行
	head := make([]byte, headBytes)
	hn, _ := f.ReadAt(head, 0)
	headPart := keepFirstLines(trimToLastNewline(head[:hn]), outputHeadLines)

	// tail 段：从第一个完整行开始，且只留后 outputTailLines 行
	tail := make([]byte, tailBytes)
	tn, _ := f.ReadAt(tail, size-int64(tailBytes))
	tailPart := keepLastLines(trimFromFirstNewline(tail[:tn]), outputTailLines)

	headText, headFolded := foldLongLines(string(headPart), true)
	tailText, tailFolded := foldLongLines(string(tailPart), false)

	omitted := size - int64(len(headPart)) - int64(len(tailPart))
	// 中间的省略标记要显式写出来：模型看到首尾直接拼在一起，很容易
	// 误以为中间没有内容，进而得出错误结论。
	data := headText + "\n…[中间省略 " + humanBytes(omitted) + "]…\n" + tailText

	return outputView{
		Data:        data,
		Total:       size,
		NextCursor:  size,
		Mode:        "head-tail",
		Omitted:     omitted,
		FoldedLines: headFolded + tailFolded,
	}, nil
}

// alignCursorDown 把 cursor 前移到 UTF-8 字符边界。
//
// cursor 落在某个多字节字符内部时返回该字符的起始偏移，否则原样返回。
// 这是增量读取不产生 U+FFFD 乱码的前提。
func alignCursorDown(f *os.File, cursor, size int64) int64 {
	if cursor <= 0 {
		return 0
	}
	if cursor > size {
		return size
	}
	// 一个 UTF-8 字符最长 4 字节，向前最多回退 3 字节即可覆盖所有情况
	start := cursor - 3
	if start < 0 {
		start = 0
	}
	// 多读 4 字节，保证能完整解出 cursor 处那个字符
	window := make([]byte, (cursor-start)+4)
	n, err := f.ReadAt(window, start)
	if n == 0 && err != nil {
		return cursor
	}
	window = window[:n]
	off := int(cursor - start)
	if off <= 0 || off > len(window) {
		return cursor
	}

	for i := off - 1; i >= 0; i-- {
		if window[i]&0xC0 == 0x80 {
			continue // 续字节（0b10xxxxxx），继续往前找起始字节
		}
		_, sz := utf8.DecodeRune(window[i:])
		if sz > 1 && i+sz > off {
			return start + int64(i) // cursor 落在该字符内部，回退到字符起点
		}
		return cursor // 已对齐
	}
	return cursor
}

// trimToLastNewline 把 head 缓冲区截到最后一个换行符之后，避免出现半行。
// 缓冲区里完全没有换行（一整行就超过阈值）时退化为按字符边界截断。
func trimToLastNewline(b []byte) []byte {
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		return b[:i+1]
	}
	return trimRuneTail(b)
}

// trimFromFirstNewline 把 tail 缓冲区从第一个换行符之后开始，避免出现半行。
// 缓冲区里完全没有换行时退化为去掉开头的残字节。
func trimFromFirstNewline(b []byte) []byte {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[i+1:]
	}
	return trimRuneHead(b)
}

// keepFirstLines 只保留前 n 行（含行尾换行符）。n <= 0 表示不限制。
func keepFirstLines(b []byte, n int) []byte {
	if n <= 0 {
		return b
	}
	count := 0
	for i := 0; i < len(b); i++ {
		if b[i] != '\n' {
			continue
		}
		count++
		if count >= n {
			return b[:i+1]
		}
	}
	return b
}

// keepLastLines 只保留后 n 行。n <= 0 表示不限制。
func keepLastLines(b []byte, n int) []byte {
	if n <= 0 {
		return b
	}
	// 末尾的换行符表示「上一行结束」，本身不算要保留的行
	end := len(b)
	if end > 0 && b[end-1] == '\n' {
		end--
	}
	count := 0
	for i := end - 1; i >= 0; i-- {
		if b[i] != '\n' {
			continue
		}
		count++
		if count >= n {
			return b[i+1:]
		}
	}
	return b
}

// foldLongLines 逐行折叠超长行，返回折叠后的文本与被折叠的行数。
//
// tailTruncated 表示 s 的末尾并不是行的真实结尾（读取窗口在此处被截断），
// 此时不能声称「本行共 N 字符」—— 那会把窗口长度当成行长度。
//
// 折叠而不是丢弃：保留开头 400 个字符足够判断这一行是什么（如 JSON 的
// 前几个字段、日志的时间戳与级别），同时告诉模型还有多少没显示，
// 需要全文时可以按提示去读日志文件。
func foldLongLines(s string, tailTruncated bool) (string, int) {
	lines := strings.Split(s, "\n")
	folded := 0
	for i, ln := range lines {
		r := []rune(ln)
		if len(r) <= maxDisplayLineRunes {
			continue
		}
		folded++
		if tailTruncated && i == len(lines)-1 {
			lines[i] = string(r[:maxDisplayLineRunes]) + "…[本行过长，仅显示前 " +
				strconv.Itoa(maxDisplayLineRunes) + " 字符]"
			continue
		}
		lines[i] = string(r[:maxDisplayLineRunes]) +
			fmt.Sprintf("…[本行共 %d 字符，省略 %d 字符]", len(r), len(r)-maxDisplayLineRunes)
	}
	return strings.Join(lines, "\n"), folded
}

// trimRuneTail 去掉末尾不完整的 UTF-8 字符（避免截断产生乱码）。
func trimRuneTail(b []byte) []byte {
	for len(b) > 0 {
		r, size := utf8.DecodeLastRune(b)
		// size > 1 表示是完整的合法字符（含 U+FFFD 本身的三字节形式）
		if r != utf8.RuneError || size > 1 {
			return b
		}
		b = b[:len(b)-1]
	}
	return b
}

// trimRuneHead 去掉开头不完整的 UTF-8 字符（续字节 0b10xxxxxx）。
func trimRuneHead(b []byte) []byte {
	i := 0
	for i < len(b) && b[i]&0xC0 == 0x80 {
		i++
	}
	return b[i:]
}

// ==================== 工具函数 ====================

// jobOwner 解析当前调用所属的会话归属，用于 shell 任务的多连接隔离。
//
// 优先级与 task 系统保持一致（复用同一份 session ID，不重复注入）：
//  1. context 中的 session ID（server 模式，每个 WebSocket 连接独立）
//  2. LITE_SESSION_ID 环境变量（CLI 模式兼容）
//  3. "default"（单用户本地场景）
func jobOwner(ctx context.Context) string {
	if ctx != nil {
		if id := task.SessionIDFromContext(ctx); id != "" {
			return id
		}
	}
	if id := os.Getenv("LITE_SESSION_ID"); id != "" {
		return id
	}
	return "default"
}

// jobsDir 返回任务文件目录，跨平台使用 os.TempDir()。
func jobsDir() string {
	dir := filepath.Join(os.TempDir(), "lite-agent", "jobs")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func readExitFile(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

func randomJobID() string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "j" + strconv.FormatInt(time.Now().UnixNano()%1679616, 36)
	}
	out := make([]byte, 5)
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)]
	}
	return "j" + string(out)
}

func sortJobSnapshots(s []JobSnapshot) {
	// 运行中的在前，其次按开始时间倒序
	for i := 1; i < len(s); i++ {
		for k := i; k > 0; k-- {
			if jobSnapshotLess(s[k], s[k-1]) {
				s[k], s[k-1] = s[k-1], s[k]
				continue
			}
			break
		}
	}
}

func jobSnapshotLess(a, b JobSnapshot) bool {
	ar, br := a.Status == JobRunning, b.Status == JobRunning
	if ar != br {
		return ar
	}
	return a.StartedAt.After(b.StartedAt)
}

func sortJobPtrsByStart(s []*Job) {
	startOf := func(j *Job) time.Time {
		j.mu.RLock()
		defer j.mu.RUnlock()
		return j.StartedAt
	}
	for i := 1; i < len(s); i++ {
		for k := i; k > 0; k-- {
			if startOf(s[k]).Before(startOf(s[k-1])) {
				s[k], s[k-1] = s[k-1], s[k]
				continue
			}
			break
		}
	}
}
