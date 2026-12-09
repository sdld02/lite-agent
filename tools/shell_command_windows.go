//go:build windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	createNoWindow        = 0x08000000
	createNewProcessGroup = 0x00000200
	processQueryLimited   = 0x1000
	stillActive           = 259
)

// setDetach 在 Windows 上做两件事：
//   - CREATE_NO_WINDOW：避免每次执行闪一个控制台黑窗口（用户明确要求"不展示窗口"）；
//   - CREATE_NEW_PROCESS_GROUP：让进程树可被 taskkill /T 整棵杀掉。
//
// 注意：Windows 没有 setsid，但父进程退出本身不会级联杀子进程，
// 所以"agent 退出后 job 继续跑"是天然成立的。
func setDetach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNoWindow | createNewProcessGroup,
		HideWindow:    true,
	}
}

// killProcessGroup 用 taskkill /T 杀掉整棵进程树。
// hard=false → 不带 /F（发送关闭请求）；hard=true → 强制终止。
func killProcessGroup(pid int, hard bool) error {
	if pid <= 0 {
		return nil
	}
	args := []string{"/T", "/PID", strconv.Itoa(pid)}
	if hard {
		args = append(args, "/F")
	}
	cmd := exec.Command("taskkill", args...)
	setDetach(cmd)
	return cmd.Run()
}

// processAlive 探测 pid 是否仍然存活（用于孤儿认领）。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)

	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true // 拿不到退出码时保守认为还活着
	}
	return code == stillActive
}

// processGroupAlive 判断是否还有存活的后台进程。
//
// Windows 没有 POSIX 进程组，taskkill /T 本身就是按父子关系遍历，
// 这里退化为探测 pid 本身是否存活即可满足「清理遗留进程」的需求。
func processGroupAlive(pid int) bool {
	return processAlive(pid)
}

// isSessionLeader 在 Windows 上没有等价语义：CREATE_NEW_PROCESS_GROUP 不保证
// pid 与进程组一一对应，也无法据此识别 pid 复用，因此一律返回 true。
// 误杀风险由 Kill 侧的「孤儿任务不可终止」规则兜底。
func isSessionLeader(pid int) bool {
	return pid > 0
}

// consoleEncodingPrelude 在用户命令之前设置控制台输出编码。
//
// 背景：Windows 控制台默认代码页是 936(GBK)，PowerShell 会按这个代码页把
// 字符串编码后写入 stdout。而 Go 侧是直接读文件字节、按 UTF-8 解释，于是
// 所有中文都变成 "����"。这段 prelude 把控制台编码切到 UTF-8，使落盘内容
// 本身就是合法 UTF-8 —— 比在 Go 侧猜编码更可靠，也不会破坏增量读取依赖的
// 「文件字节偏移 == cursor」这一不变式（转码会改变字节长度）。
//
// 放在用户命令之前是安全的：$? / $LASTEXITCODE 的取值发生在整段脚本末尾，
// 不会被这条语句污染。用 try/catch 包裹是因为在没有控制台的场景下
// 设置 OutputEncoding 可能抛出 "句柄无效"，不能让命令因此失败。
const consoleEncodingPrelude = "try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch { }\n"

// shellUTF8Disabled 允许关闭上面的自动转码。
// 少数场景需要原始字节：命令输出二进制（图片、压缩包）、或下游显式依赖 GBK。
// 用环境变量而不是参数，避免为此膨胀工具签名。
var shellUTF8Disabled = os.Getenv("LITE_SHELL_DISABLE_UTF8") == "1"

var (
	shellPathOnce sync.Once
	shellPathVal  string
)

// shellPath 选择执行命令用的 shell：优先 PowerShell 7 (pwsh)，回退到系统自带 powershell。
// 不支持 cmd.exe —— 它的 %errorlevel% 在解析期展开，复合命令下拿到的是旧值，
// 为它单独维护一套退出码语义不划算。
func shellPath() string {
	shellPathOnce.Do(func() {
		if p, err := exec.LookPath("pwsh"); err == nil {
			shellPathVal = p
			return
		}
		shellPathVal = "powershell"
	})
	return shellPathVal
}

// wrapCommand 给用户命令追加收尾逻辑，把退出码写入 exitPath。
//
// PowerShell 的退出码语义与 POSIX 不同，必须这样写：
//   - $? 是布尔值（上一条语句是否成功），不是数字；
//   - $LASTEXITCODE 只在调用外部可执行文件后更新，且是"粘性"的（不会自动重置），
//     所以必须先判 $? 再取值，否则 cmdlet 失败时会读到上一条外部命令的旧值。
//
// 命令若以反引号续行符结尾，单个换行会被续行吃掉，因此改用两个换行。
//
// 与 Unix 版的差异：Unix 侧用 { } 分组包裹用户命令，使 "cmd &&" 这类残缺
// 语法在解析期就报错，而不是被收尾语句补全成合法命令。PowerShell 这边
// 暂未做同等处理 —— 本机没有 Windows 环境可验证 & { } 包裹对 $LASTEXITCODE
// 传播、exit 生效范围、脚本块作用域的实际影响，贸然改动风险大于收益。
// 已知影响面有限：&& / || 链只在 PowerShell 7+ 可用，而 PS5 下这类写法
// 本来就会直接报语法错误。
func wrapCommand(command, exitPath string) string {
	sep := "\n"
	if strings.HasSuffix(strings.TrimRight(command, " \t"), "`") {
		sep = "\n\n"
	}
	ec := "$(if ($?) { if ($null -ne $LASTEXITCODE) { [int]$LASTEXITCODE } else { 0 } } else { 1 })"
	prelude := consoleEncodingPrelude
	if shellUTF8Disabled || startsWithParamBlock(command) {
		prelude = ""
	}
	return prelude + command + sep + "$__la_ec = " + ec +
		"; Set-Content -LiteralPath " + psQuote(exitPath) +
		" -Value $__la_ec -NoNewline -Encoding ascii"
}

// psQuote 用单引号包裹路径，PowerShell 中单引号内的单引号需写成两个。
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// startsWithParamBlock 判断命令是否以 param(...) 块开头。
//
// PowerShell 要求 param 块必须是作用域内的第一条语句，在它前面插入任何语句
// 都会让它失效。对这类命令只能放弃自动编码修正（中文可能乱码），
// 否则会从「输出乱码」恶化成「命令直接跑不起来」。
func startsWithParamBlock(cmd string) bool {
	s := strings.TrimLeft(cmd, " \t\r\n")
	if len(s) < 6 || !strings.EqualFold(s[:5], "param") {
		return false
	}
	switch s[5] {
	case '(', ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

// shellArgs 返回以命令字符串执行所需的 PowerShell 参数。
// -NoProfile 避免用户 profile 干扰，-NonInteractive 避免意外阻塞等待输入。
func shellArgs(script string) []string {
	return []string{"-NoProfile", "-NonInteractive", "-Command", script}
}

// killNeedsGrace 表示 killProcessGroup(pid, false) 是否真能给进程「体面退出」的机会。
//
// Windows 的 taskkill 不带 /F 只是给窗口发 WM_CLOSE，控制台程序收不到也不处理，
// 等宽限期没有任何意义，只会让每次 kill 白等 2 秒。因此这里直接返回 false，
// 由 Kill 走「立即强制终止」路径。
func killNeedsGrace() bool { return false }

// exitInfo 从 cmd.Wait() 的返回值解析任务终态。
// Windows 没有 POSIX 信号，被强制终止时由 exit code 体现。
func exitInfo(werr error) (JobStatus, int, string) {
	if werr == nil {
		return JobExited, 0, ""
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		return JobExited, ee.ExitCode(), ""
	}
	return JobKilled, -1, ""
}
