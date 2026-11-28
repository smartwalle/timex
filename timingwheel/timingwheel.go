// Package timingwheel 实现了一个层级化定时轮（Hierarchical Timing Wheel），用于调度大量延时任务。
//
// 工作原理：
//
//  1. 时间轮由固定数量的桶（bucket）组成，桶数量会向上取整到 2 的幂，便于用位运算取模。
//  2. worker 协程每隔一个 tick 推进一次指针，每次只处理指针当前所在的桶。
//  3. 延迟落在单轮周期内的任务直接放入目标桶；超过单轮周期的任务用 remainingRounds
//     记录还需要等待几轮，等轮到自己时才会真正触发。
//  4. 任务的触发时间被量化到 tick 网格上，误差不超过一个 tick，且保证不会提前触发。
//
// 并发模型：
//
//   - 调度方与 worker 之间通过互斥锁保护的等待队列通信，调度方不会因为队列写满而阻塞；
//   - 任务状态用 CAS 在 init / cancelled / expired 之间跃迁，一个任务只会被触发一次；
//   - 任务默认在 worker 协程中同步执行，可以通过 WithTaskExecutor 交给外部执行器；
//   - worker 落后时不会提前触发任务，超过一轮的落后会快进指针并重新规划任务位置。
package timingwheel

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultTickDuration 默认的 tick 间隔，即时间轮的分辨率。
	DefaultTickDuration = 10 * time.Millisecond

	// DefaultWheelLength 默认的桶数量，实际值会被向上取整到 2 的幂。
	DefaultWheelLength = 512

	// MinTickDuration 允许的最小 tick 间隔。
	//
	// tick 间隔决定指针推进的频率，过小的间隔会让 worker 空转并持续消耗 CPU，
	// 因此这里设置下限。
	MinTickDuration = time.Millisecond

	// MaxTickDuration 允许的最大 tick 间隔。
	MaxTickDuration = time.Hour

	// MaxWheelLength 允许的最大桶数量。
	//
	// 桶数量只影响精度不影响可调度的延迟上限，超过该值时内存占用得不偿失。
	MaxWheelLength = 1 << 16
)

// maxTransferPerTick 单个 tick 内最多从等待队列搬运到桶中的任务数，
// 避免任务量过大时长时间占用 worker 协程，导致其他任务无法按时触发。
const maxTransferPerTick = 100000

// 调度失败时返回的错误。
var (
	// ErrTimerStopped 定时轮已经停止，无法再接收任务。
	ErrTimerStopped = errors.New("timingwheel: timer is stopped")

	// ErrTooManyPending 待触发任务数超过上限。
	ErrTooManyPending = errors.New("timingwheel: too many pending tasks")
)

// Task 的状态，取值只会发生一次跃迁：init -> expired / cancelled。
const (
	stateInit int32 = iota
	stateCancelled
	stateExpired
)

// Task 表示一个已经注册到时间轮上的定时任务。
//
// 任务只能被触发一次：要么到期触发（Expired），要么被主动取消（Cancelled）。
type Task struct {
	// deadline 任务的到期时间，创建后不再变化。
	deadline time.Time

	// fn 到期后执行的回调。
	fn func()

	// ch After 专用，任务被取消时关闭该 channel。
	ch chan time.Time

	// timer 所属的时间轮。
	timer *Timer

	// state 任务状态，通过 CAS 在 init、cancelled、expired 之间跃迁。
	state atomic.Int32

	// remainingRounds 还需要等待的轮数，只在 worker 协程中读写，无需加锁。
	remainingRounds int64
}

// Deadline 返回任务的到期时间。
func (t *Task) Deadline() time.Time {
	return t.deadline
}

// Cancel 取消任务。任务尚未触发也尚未被取消时取消成功并返回 true，
// 否则返回 false。取消后回调不会再被执行。
func (t *Task) Cancel() bool {
	if t == nil {
		return false
	}
	if t.state.CompareAndSwap(stateInit, stateCancelled) {
		t.timer.pendingCount.Add(-1)
		t.closeChan()
		return true
	}
	return false
}

// Expired 判断任务是否已经到期触发。
func (t *Task) Expired() bool {
	return t != nil && t.state.Load() == stateExpired
}

// Cancelled 判断任务是否已经被取消。
func (t *Task) Cancelled() bool {
	return t != nil && t.state.Load() == stateCancelled
}

// Timer 是一个层级化定时轮，用于调度大量延时任务。
//
// Timer 内部会启动一个 worker 协程，使用完毕后必须调用 Stop 释放该协程。
type Timer struct {
	// pendingCount 尚未触发的任务数。
	pendingCount atomic.Int64

	// expiredCount 已经触发的任务总数。
	expiredCount atomic.Int64

	// rejectedCount 因为超过上限或定时轮已停止而被拒绝的任务总数。
	rejectedCount atomic.Int64

	// tickDuration 指针推进一次的间隔，即时间轮的分辨率。
	tickDuration time.Duration

	// wheelLength 桶数量，2 的幂。
	wheelLength int

	// mask wheelLength-1，用位运算代替取模。
	mask int64

	// tick 已经处理完的 tick 数量，同时也是下一个要处理的 tick 序号。
	tick atomic.Int64

	// startTime 时间轮的起点，同时用作 tick 的对齐基准。
	startTime time.Time

	// maxPendingTasks 待触发任务数上限，0 表示不限制。
	maxPendingTasks int

	// executor 任务执行器，为 nil 时在 worker 协程中同步执行。
	executor func(func())

	// mu 保护 buckets、pending、startTime 以及 worker 的推进过程。
	mu sync.Mutex

	// buckets 时间轮的桶。
	buckets []*bucket

	// pending 等待被搬运到桶中的任务。
	pending []*Task

	// startOnce 保证 worker 只启动一次。
	startOnce sync.Once

	// stopOnce 保证 Stop 只执行一次。
	stopOnce sync.Once

	// stopped 是否已经停止。
	stopped atomic.Int32

	// started worker 是否已经启动。
	started atomic.Bool

	// done 通知 worker 退出。
	done chan struct{}

	// workerDone 在 worker 退出后关闭。
	workerDone chan struct{}

	// stoppedTasks 停止时还没触发的任务，只在 worker 退出后写入。
	stoppedTasks []*Task
}

// NewTimer 创建一个定时轮。
//
// 默认参数：tick 间隔 10ms、桶数量 512，即一轮覆盖 512 * 10ms = 5.12s，
// 超过一轮的任务依靠轮次计数继续等待。
//
// 各 With* 选项对非法取值会自行修正为默认值，因此这里不会失败。
func NewTimer(opts ...Option) *Timer {
	t := &Timer{
		tickDuration: DefaultTickDuration,
		wheelLength:  DefaultWheelLength,
		startTime:    time.Now(),
		done:         make(chan struct{}),
		workerDone:   make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	t.wheelLength = nextPowerOfTwo(t.wheelLength)
	t.mask = int64(t.wheelLength - 1)
	t.buckets = make([]*bucket, t.wheelLength)
	for i := range t.buckets {
		t.buckets[i] = &bucket{}
	}
	return t
}

// AfterFunc 在 delay 之后执行 fn，返回的任务可用于取消本次调度。
//
// 如果定时轮已经停止或者待触发任务数超过上限，返回 ErrTimerStopped 或 ErrTooManyPending，
// 此时回调不会被执行。
func (t *Timer) AfterFunc(delay time.Duration, fn func()) (*Task, error) {
	return t.AtFunc(time.Now().Add(delay), fn)
}

// AtFunc 在绝对时间点 deadline 执行 fn，返回的任务可用于取消本次调度。
//
// 如果定时轮已经停止或者待触发任务数超过上限，返回 ErrTimerStopped 或 ErrTooManyPending，
// 此时回调不会被执行。
func (t *Timer) AtFunc(deadline time.Time, fn func()) (*Task, error) {
	return t.newTask(deadline, fn, nil)
}

// newTask 构造并注册一个任务。ch 非 nil 时，任务被取消会关闭该 channel。
func (t *Timer) newTask(deadline time.Time, fn func(), ch chan time.Time) (*Task, error) {
	t.start()
	task := &Task{
		deadline: deadline,
		fn:       fn,
		ch:       ch,
		timer:    t,
	}

	// 检查是否停止与入队必须在同一个临界区内，否则任务可能在停止之后才入队，
	// 既不会被触发也不会被取消，成为丢失任务。
	t.mu.Lock()
	if t.stopped.Load() == 1 {
		t.mu.Unlock()
		task.state.Store(stateCancelled)
		t.rejectedCount.Add(1)
		return task, ErrTimerStopped
	}
	if t.maxPendingTasks > 0 && t.pendingCount.Load() >= int64(t.maxPendingTasks) {
		t.mu.Unlock()
		task.state.Store(stateCancelled)
		t.rejectedCount.Add(1)
		return task, ErrTooManyPending
	}
	t.pendingCount.Add(1)
	t.pending = append(t.pending, task)
	t.mu.Unlock()
	return task, nil
}

// After 类似于 time.After，在 delay 之后向返回的 channel 写入一次当前时间。
// channel 带有 1 个缓冲，即使没有接收者也不会阻塞 worker。
//
// 返回的 channel 一定会终止：
//
//   - 任务正常到期时，channel 收到触发时刻；
//   - 定时轮在任务到期前被停止时，任务被取消，channel 被关闭，
//     接收方立刻得到零值，不会一直阻塞。
//
// 如果定时轮已经停止或者待触发任务数超过上限，返回错误。
func (t *Timer) After(delay time.Duration) (<-chan time.Time, error) {
	ch := make(chan time.Time, 1)
	if _, err := t.newTask(time.Now().Add(delay), func() {
		select {
		case ch <- time.Now():
		default:
		}
	}, ch); err != nil {
		return nil, err
	}
	return ch, nil
}

// Stop 停止定时轮并返回所有尚未触发的任务，这些任务会被标记为已取消。
//
// Stop 保证：
//
//   - 停止后不再接受新任务，调度会返回 ErrTimerStopped；
//   - 所有尚未触发的任务都会被取消，After 返回的 channel 会被关闭；
//   - 返回前会等待 worker 退出，因此默认（同步执行）下所有已触发的回调都已执行完毕。
//
// 如果使用了 WithTaskExecutor 且执行器是异步的，Stop 只保证 worker 已退出，
// 已经在执行器中的回调可能仍在运行，是否等待由执行器自身决定。
//
// Stop 可以重复调用，只有第一次调用会真正停止 worker。
//
// 注意：Stop 会等待 worker 退出，因此不能在任务回调中调用，否则会死锁；
// 回调如果一直不返回，Stop 也会一直等待，需要立即退出时用 WithTaskExecutor
// 把回调挪到其它协程。
func (t *Timer) Stop() []*Task {
	t.stopOnce.Do(func() {
		// stopped 与 pending 使用同一把锁，保证不会出现“停止之后才入队”的任务。
		t.mu.Lock()
		t.stopped.Store(1)
		t.mu.Unlock()
		close(t.done)
	})
	// 保证 worker 一定存在，这样 workerDone 一定会被关闭。
	t.start()
	<-t.workerDone
	return t.stoppedTasks
}

// PendingTasks 返回尚未触发的任务数量。
func (t *Timer) PendingTasks() int {
	return int(t.pendingCount.Load())
}

// ExpiredTasks 返回已经触发的任务总数。
func (t *Timer) ExpiredTasks() int {
	return int(t.expiredCount.Load())
}

// RejectedTasks 返回因为定时轮停止或超过任务数上限而被拒绝的任务总数。
func (t *Timer) RejectedTasks() int {
	return int(t.rejectedCount.Load())
}

// Lag 返回 worker 落后于调度计划的时间长度。
//
// 正常运行时接近 0；如果持续变大，说明回调执行时间过长或者系统被长时间抢占。
// 定时轮尚未启动或者已经停止时返回 0。
func (t *Timer) Lag() time.Duration {
	if !t.started.Load() || t.stopped.Load() == 1 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// 按调度计划，此刻应该已经处理完的 tick 数量。
	expected := int64(time.Since(t.startTime) / t.tickDuration)
	lagTicks := expected - t.tick.Load()
	if lagTicks <= 0 {
		return 0
	}
	return time.Duration(lagTicks) * t.tickDuration
}

// Stopped 返回定时轮是否已经停止。
func (t *Timer) Stopped() bool {
	return t.stopped.Load() == 1
}

// TickDuration 返回指针推进的间隔，也就是时间轮的分辨率。
func (t *Timer) TickDuration() time.Duration {
	return t.tickDuration
}

// WheelLength 返回桶数量。
func (t *Timer) WheelLength() int {
	return t.wheelLength
}

// TicksPerWheel 返回一轮覆盖的时间跨度，等于 WheelLength * TickDuration。
func (t *Timer) TicksPerWheel() time.Duration {
	return time.Duration(t.wheelLength) * t.tickDuration
}

// start 启动 worker 协程，只会执行一次。
func (t *Timer) start() {
	t.startOnce.Do(func() {
		// 以启动时刻作为时间轮起点，保证 tick 与 startTime 对齐，
		// 不会出现因为定时轮闲置过久而空转补 tick 的情况。
		t.mu.Lock()
		t.startTime = time.Now()
		t.mu.Unlock()
		t.started.Store(true)
		go t.worker()
	})
}

// worker 推进时间轮。
func (t *Timer) worker() {
	defer close(t.workerDone)
	for {
		now := time.Now()
		tick := t.tick.Load()
		next := t.startTime.Add(time.Duration(tick) * t.tickDuration)
		wait := time.Until(next)
		if wait < 0 {
			// 落后超过一轮时直接快进指针并重新规划任务位置，
			// 否则会逐个 tick 空转追赶，白白消耗 CPU。
			if -wait > t.TicksPerWheel() {
				t.resync(now)
			}
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			t.advance(time.Now())
		case <-t.done:
			timer.Stop()
			t.stoppedTasks = t.drain()
			return
		}
	}
}

// advance 推进一个 tick：先把等待队列中的任务放进桶，再触发当前桶中到期的任务。
func (t *Timer) advance(now time.Time) {
	tick := t.tick.Load()
	t.mu.Lock()
	// 1. 搬运等待队列中的任务到对应的桶。
	if n := len(t.pending); n > 0 {
		pending := t.pending
		t.pending = nil
		if n > maxTransferPerTick {
			t.pending = pending[maxTransferPerTick:]
			pending = pending[:maxTransferPerTick]
		}
		for _, task := range pending {
			t.replan(task, tick)
		}
	}
	// 2. 处理当前指针所在的桶。
	fired, requeue := t.expireBucket(tick, now)
	// 3. 把还没到点的任务排到后面的 tick。
	for _, task := range requeue {
		t.requeueLater(task, tick)
	}
	t.mu.Unlock()

	// 4. 在锁外执行回调，回调里可以继续调度任务。
	for _, task := range fired {
		t.fire(task)
	}
	// 回调执行完，这个 tick 才算真正结束。
	t.tick.Store(tick + 1)
}

// resync 在 worker 落后过多时快进指针，并把所有任务重新规划到新的 tick 上。
func (t *Timer) resync(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	target := int64(now.Sub(t.startTime)/t.tickDuration) + 1
	if target <= t.tick.Load() {
		return
	}
	// 先取出所有任务再重新入桶，避免在遍历桶的同时修改桶。
	var all []*Task
	for _, b := range t.buckets {
		all = append(all, b.tasks...)
		b.tasks = nil
	}
	for _, task := range all {
		t.replan(task, target)
	}
	t.tick.Store(target)
}

// calcTicks 计算任务到期所在的 tick 位置。
//
// 向上取整，保证任务不会提前触发。
func (t *Timer) calcTicks(deadline time.Time) int64 {
	rel := deadline.Sub(t.startTime)
	if rel <= 0 {
		return 0
	}
	// 这里用商加余数的方式而不是 (rel + tick - 1) / tick，避免 rel 极大时溢出。
	ticks := int64(rel / t.tickDuration)
	if rel%t.tickDuration != 0 {
		ticks++
	}
	return ticks
}

// replan 把任务安排到 tick 及其之后，并计算还需要等待的轮数。
//
//	ticks          = max(任务到期的 tick, tick)
//	remainingRounds = (ticks - tick) / wheelLength
//	bucket         = ticks % wheelLength
func (t *Timer) replan(task *Task, tick int64) {
	ticks := t.calcTicks(task.deadline)
	if ticks < tick {
		ticks = tick
	}
	task.remainingRounds = (ticks - tick) / int64(t.wheelLength)
	t.buckets[ticks&t.mask].add(task)
}

// requeueLater 把还没到点的任务排到下一个 tick，避免提前触发。
func (t *Timer) requeueLater(task *Task, tick int64) {
	ticks := tick + 1
	if calculated := t.calcTicks(task.deadline); calculated > ticks {
		ticks = calculated
	}
	task.remainingRounds = (ticks - tick) / int64(t.wheelLength)
	t.buckets[ticks&t.mask].add(task)
}

// fire 执行任务回调。
func (t *Timer) fire(task *Task) {
	if task.fn == nil {
		return
	}
	if t.executor != nil {
		t.executor(task.fn)
		return
	}
	task.fn()
}

// drain 取出所有尚未触发的任务并标记为已取消。
func (t *Timer) drain() []*Task {
	t.mu.Lock()
	defer t.mu.Unlock()
	all := make([]*Task, 0, len(t.pending))
	all = append(all, t.pending...)
	t.pending = nil
	for _, b := range t.buckets {
		all = append(all, b.tasks...)
		b.tasks = nil
	}
	for _, task := range all {
		if task.state.CompareAndSwap(stateInit, stateCancelled) {
			t.pendingCount.Add(-1)
			task.closeChan()
		}
	}
	return all
}

// bucket 是时间轮上的一个桶，保存落在该 tick 上的任务。
// 只有 worker 协程会访问桶，因此不需要加锁。
type bucket struct {
	tasks []*Task
}

// add 把任务加入桶。
func (b *bucket) add(task *Task) {
	b.tasks = append(b.tasks, task)
}

// expire 处理桶中的任务：
//
//   - 还需要等待轮数的任务留在桶里并把轮数减一；
//   - 已经到点且没有被取消的任务被取出返回；
//   - 还没到点的任务交给调用方重新排期，避免 worker 追赶时提前触发。
func (b *bucket) expire(now time.Time) (fired, requeue []*Task) {
	if len(b.tasks) == 0 {
		return nil, nil
	}
	keep := b.tasks[:0]
	for _, task := range b.tasks {
		if task.remainingRounds > 0 {
			task.remainingRounds--
			keep = append(keep, task)
			continue
		}
		if now.Before(task.deadline) {
			requeue = append(requeue, task)
			continue
		}
		if task.tryExpire() {
			fired = append(fired, task)
		}
	}
	for i := len(keep); i < len(b.tasks); i++ {
		b.tasks[i] = nil
	}
	b.tasks = keep
	return fired, requeue
}

// expireBucket 处理当前 tick 对应的桶。
func (t *Timer) expireBucket(tick int64, now time.Time) (fired, requeue []*Task) {
	b := t.buckets[tick&t.mask]
	fired, requeue = b.expire(now)
	if len(b.tasks) == 0 {
		// 桶空了就把底层数组一起释放掉，避免长期持有大数组。
		b.tasks = nil
	}
	return fired, requeue
}

// closeChan 关闭 After 使用的 channel。
//
// 只有把状态从 init 切换到 cancelled 的那一方会调用它，
// 而触发路径同样需要先抢占状态，因此这里不会与发送操作竞争。
func (t *Task) closeChan() {
	if t.ch != nil {
		close(t.ch)
	}
}

// tryExpire 把任务状态从 init 切换到 expired，只有切换成功的调用方才负责执行回调。
func (t *Task) tryExpire() bool {
	if t.state.CompareAndSwap(stateInit, stateExpired) {
		t.timer.pendingCount.Add(-1)
		t.timer.expiredCount.Add(1)
		return true
	}
	return false
}

// nextPowerOfTwo 返回大于等于 n 的最小的 2 的幂。
func nextPowerOfTwo(n int) int {
	if n <= 1 {
		return 1
	}
	n--
	n |= n >> 1
	n |= n >> 2
	n |= n >> 4
	n |= n >> 8
	n |= n >> 16
	n |= n >> 32
	return n + 1
}
