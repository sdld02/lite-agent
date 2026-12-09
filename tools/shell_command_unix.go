//go:build !windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

// setDetach 让子进程脱离 agent 的会话与控制终端（等价于 setsid 命令）。
//
// 两个收益：
//  1. agent 被 Ctrl-C / 关闭终端时，job 不会被连带杀掉 —— 这是"工具重启后
//     后台任务还活着"的前提；
//  2. 新会话首进程满足 pid == pgid == sid，因此 kill(-pid, sig) 能精确杀掉
//     整棵进程树（npm → node → esbuild 这类多级派生）。
func setDetach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// killProcessGroup 向 job 的整个进程组发送信号。
// hard=false → SIGTERM（给进程清理机会）；hard=true → SIGKILL。
func killProcessGroup(pid int, hard bool) error {
	if pid <= 0 {
		return nil
	}
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGKILL
	}
	return syscall.Kill(-pid, sig)
}

// processAlive 探测 pid 是否仍然存活（用于 agent 重启后的孤儿认领）。
// EPERM 说明进程存在但无权限，同样视为存活。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// processGroupAlive 判断 pid 对应的进程组里是否还有成员存活。
//
// 用 signal 0 做纯存在性探测，不会真的给任何人发信号。用途是识别
// 「命令本身已退出、但留下了仍在运行的后台子进程」这种残留情况。
func processGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || err == syscall.EPERM
}

// isSessionLeader 判断 pid 是否为自己的进程组组长。
//
// job 由 setsid 启动，pid == pgid 是它的固有特征。若该 pid 已被系统复用给
// 普通进程，pgid 通常不等于 pid；据此可以识别出「这个 pid 已经不是原来的 job」，
// 避免 recover 误认领后对着一个无关进程组发信号。
func isSessionLeader(pid int) bool {
	if pid <= 0 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return false
	}
	return pgid == pid
}

var (
	shellPathOnce sync.Once
	shellPathVal  string
)

// shellPath 选择执行命令用的 shell。
//
// 默认偏向 bash 而非 /bin/sh：
//   - 模型训练数据以 bash 语义为主，POSIX sh 会让 [[ ]]、数组、source 等写法静默失败；
//   - macOS 上 /bin/sh 是 bash 3.2 的 POSIX 模式，坑更多。
//
// 优先选用版本更高的 bash（Homebrew 安装的 bash 5 支持 declare -A 等语法）。
func shellPath() string {
	shellPathOnce.Do(func() {
		candidates := []string{
			"/opt/homebrew/bin/bash", // Apple Silicon Homebrew
			"/usr/local/bin/bash",    // Intel Homebrew
			"/bin/bash",              // 系统自带（macOS 为 3.2）
		}
		for _, p := range candidates {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				shellPathVal = p
				return
			}
		}
		if p, err := exec.LookPath("bash"); err == nil {
			shellPathVal = p
			return
		}
		shellPathVal = "/bin/sh"
	})
	return shellPathVal
}

// wrapCommand 给用户命令追加一段收尾逻辑：把退出码写入 exitPath。
//
// 为什么需要它：收尾语句是整段脚本的最后一条命令，它的成功执行会把 shell
// 进程的退出码重置为 0，所以 cmd.Wait() 拿到的退出码对 `false`、命令不存在、
// `sh -c 'exit 7'` 这类失败是不可信的 —— 真实退出码只能靠这个文件传递。
// 另一层作用：agent 进程重启后无法再 waitpid，exitPath 是唯一可用的退出码来源。
//
// 命令若以反斜杠续行符结尾，单个换行会被续行吃掉，导致收尾语句被拼进
// 原命令；此时改用两个换行，让第一个被续行吃掉、第二个正常断句。
//
// 命令内部若含 exit / exec，收尾逻辑不会执行（.exit 缺失），此时由
// Job.finish 回退到 cmd.Wait() 的退出码，并把该值补写进 .exit。
//
// 用户命令必须用 { } 分组包裹，不能裸拼在收尾语句前面。原因是 bash 允许
// 逻辑运算符跨行续接：裸拼时 "echo hi &&" 会和下一行的收尾语句拼成
// "echo hi && __la_ec=$?" —— 一条完全合法的命令。于是写错的命令被静默
// "修正"成成功，语法错误永远暴露不出来（模型据此得出错误结论）。
// 分组包裹后，} 不能作为 && / || / | 的右操作数，bash 会在解析阶段直接
// 报 syntax error，残缺命令得到与直接执行时一致的失败语义。
func wrapCommand(command, exitPath string) string {
	sep := "\n"
	if strings.HasSuffix(strings.TrimRight(command, " \t"), `\`) {
		sep = "\n\n"
	}
	return "{\n" + command + sep + "}\n" +
		"__la_ec=$?; printf '%d' \"$__la_ec\" > " + shellQuote(exitPath)
}

// shellQuote 用单引号包裹字符串，安全地放进 sh 命令里。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellArgs 返回以 -c 执行一整段命令所需的参数。
func shellArgs(script string) []string {
	return []string{"-c", script}
}

// killNeedsGrace 表示 killProcessGroup(pid, false) 是否能给进程「体面退出」的机会。
//
// Unix 上 SIGTERM 可以被捕获，进程有机会清理临时文件、刷盘、关闭连接，
// 因此需要保留宽限期再升级到 SIGKILL。
func killNeedsGrace() bool { return true }

// signalName 把信号转成 SIGTERM 这种常见写法，比 Go 默认的 "terminated" 更直观。
func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	default:
		return sig.String()
	}
}

// exitInfo 从 cmd.Wait() 的返回值解析任务终态。
// 被信号杀死时 exit code 无意义（记为 -1），但能拿到具体是哪个信号。
func exitInfo(werr error) (JobStatus, int, string) {
	if werr == nil {
		return JobExited, 0, ""
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return JobKilled, -1, signalName(ws.Signal())
		}
		return JobExited, ee.ExitCode(), ""
	}
	return JobKilled, -1, ""
}
