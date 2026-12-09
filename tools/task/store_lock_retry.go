package task

import (
	"errors"
	"fmt"
	"time"
)

// 锁重试参数（两个平台共用同一套，保证跨平台行为一致）。
//
// 取值依据：临界区是「读一个 JSON + 写一个 JSON」，通常在毫秒级。
// 累计等待上限约 4.4s，足以覆盖上百个进程排队的情况；同时保证
// 「持锁者卡死」时调用方最终拿到错误，而不是永久挂起。
const (
	lockMaxRetries = 50
	lockStartWait  = time.Millisecond
	lockMaxWait    = 100 * time.Millisecond
)

// errLockTimeout 表示在重试窗口内始终没有拿到锁。
//
// 调用方可以用 errors.Is 判断「只是没抢到锁」，与「文件打不开」这类
// 硬错误区分开。
var errLockTimeout = errors.New("等待文件锁超时")

// lockWithRetry 用指数退避重试一个非阻塞加锁动作。
//
// try 的返回值语义：
//   - (true, nil)  —— 拿到锁；
//   - (false, nil) —— 锁正被占用，可以重试；
//   - (false, err) —— 与「被占用」无关的硬错误，立即失败，不做无谓重试。
//
// 为什么必须有上限：调用方（Create/Update/Delete）都是先持有 s.mu 再拿文件锁。
// 若文件锁永久阻塞，s.mu 就永远不会释放，整个任务系统会死锁 —— 一次
// 「拿不到锁」被放大成「所有任务操作永久不可用」。有上限后，最坏情况只是
// 这一次调用失败。
func lockWithRetry(try func() (bool, error)) error {
	wait := lockStartWait
	var total time.Duration

	for i := 0; ; i++ {
		ok, err := try()
		if ok {
			return nil
		}
		if err != nil {
			return err
		}
		if i >= lockMaxRetries {
			return fmt.Errorf("%w：重试 %d 次、累计等待 %v",
				errLockTimeout, i+1, total.Round(time.Millisecond))
		}
		time.Sleep(wait)
		total += wait
		wait *= 2
		if wait > lockMaxWait {
			wait = lockMaxWait
		}
	}
}
