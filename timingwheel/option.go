package timingwheel

import "time"

// Option 用于配置 Timer。
type Option func(*Timer)

// WithTickDuration 设置指针推进的间隔，也就是时间轮的分辨率。
//
// 间隔越小触发越及时，但空转的协程开销越大；超出 [MinTickDuration, MaxTickDuration]
// 范围的值会被修正为默认值 DefaultTickDuration。
func WithTickDuration(d time.Duration) Option {
	return func(t *Timer) {
		if d < MinTickDuration || d > MaxTickDuration {
			d = DefaultTickDuration
		}
		t.tickDuration = d
	}
}

// WithWheelLength 设置桶数量，实际值会被向上取整到 2 的幂，默认 512。
//
// 一轮覆盖的时间跨度为 WheelLength * TickDuration，超过一轮的任务
// 依靠轮次计数继续等待，因此桶数量只影响精度，不影响可调度的最大延迟。
// 超出 [1, MaxWheelLength] 范围的值会被修正为默认值 DefaultWheelLength。
func WithWheelLength(n int) Option {
	return func(t *Timer) {
		if n < 1 || n > MaxWheelLength {
			n = DefaultWheelLength
		}
		t.wheelLength = n
	}
}

// WithMaxPendingTasks 设置待触发任务数上限，0 表示不限制，默认不限制。
//
// 生产环境建议设置上限，避免生产者快于消费者时内存无限增长。
// 超过上限时调度会返回 ErrTooManyPending。负数会被修正为 0，即不限制。
func WithMaxPendingTasks(n int) Option {
	return func(t *Timer) {
		if n < 0 {
			n = 0
		}
		t.maxPendingTasks = n
	}
}

// WithTaskExecutor 设置任务执行器。
//
// 默认在 worker 协程中同步执行任务，一个耗时的任务会阻塞同一时刻的所有其它任务。
// 传入自己的执行器（例如协程池）可以把任务挪到独立协程中执行，避免队头阻塞。
//
// 执行器需要在有限时间内返回，不能阻塞 worker 协程。
func WithTaskExecutor(executor func(func())) Option {
	return func(t *Timer) {
		t.executor = executor
	}
}
