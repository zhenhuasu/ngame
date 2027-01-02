package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"ngame/pkg/metrics"
)

// defaultWorkerWaitTimeout 是进程退出时等待后台任务收敛的默认上限。
// 有界等待避免单个阻塞任务拖住整个进程退出，超过后由调用方记录告警并继续退出。
const defaultWorkerWaitTimeout = 10 * time.Second

// WorkerSnapshot 是后台任务的健康快照，供健康检查与诊断日志使用。
type WorkerSnapshot struct {
	Name              string
	Running           bool
	LastSuccess       time.Time
	LastError         error
	ConsecutiveErrors int
}

// WorkerGroup 统一管理服务的后台周期任务与生命周期。
//
// 相比裸 go 协程：
//   - 退出时先取消再等待，确保在途事务/发布有机会收敛；
//   - 单个任务 panic 被捕获并计入错误计数，不会导致整个进程崩溃；
//   - 维护 last_success / consecutive_failures 指标，便于发现静默失效的后台任务。
type WorkerGroup struct {
	ctx         context.Context
	cancel      context.CancelFunc
	waitTimeout time.Duration

	wg sync.WaitGroup

	mu    sync.Mutex
	state map[string]*workerState

	// stopOnce 确保 Cancel 幂等；允许多次 Shutdown 调用。
	stopOnce sync.Once
}

type workerState struct {
	name              string
	running           bool
	lastSuccess       time.Time
	lastError         error
	consecutiveErrors int
}

// NewWorkerGroup 构造绑定到 parent context 的后台任务组。
//
// waitTimeout 为 0 时使用 10s 默认值；parent 取消会同步取消组内所有任务。
func NewWorkerGroup(parent context.Context, waitTimeout time.Duration) *WorkerGroup {
	if parent == nil {
		parent = context.Background()
	}
	if waitTimeout <= 0 {
		waitTimeout = defaultWorkerWaitTimeout
	}
	ctx, cancel := context.WithCancel(parent)
	return &WorkerGroup{
		ctx:         ctx,
		cancel:      cancel,
		waitTimeout: waitTimeout,
		state:       make(map[string]*workerState),
	}
}

// Go 以常驻函数形式注册一个后台任务。
//
// fn 返回即视为任务结束；panic 会被恢复并记录为失败。任务运行期间 running 指标为 1。
func (g *WorkerGroup) Go(name string, fn func(context.Context) error) {
	g.register(name, func(ctx context.Context) {
		err := g.invoke(name, ctx, fn)
		// Go 型任务只执行一次，结束时按结果记一次健康状态；
		// 长期循环任务使用 Every，由每轮 invok 记录成功/失败。
		g.recordResult(name, err)
	})
}

// Every 注册一个按固定周期执行的后台任务。
//
// immediate 为 true 时启动后立即执行一轮（与原先多数服务首轮立即结算的语义一致）。
// 单轮返回错误只累计失败计数，不会终止周期循环；ctx 取消后等待当前轮返回即退出。
func (g *WorkerGroup) Every(name string, interval time.Duration, immediate bool, fn func(context.Context) error) {
	if interval <= 0 {
		interval = time.Second
	}
	g.register(name, func(ctx context.Context) {
		run := func() {
			err := g.invoke(name, ctx, fn)
			g.recordResult(name, err)
		}
		if immediate {
			run()
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	})
}

// register 启动受管协程并按名称初始化状态与指标。
func (g *WorkerGroup) register(name string, body func(context.Context)) {
	if name == "" {
		name = "unnamed"
	}
	g.mu.Lock()
	st, exists := g.state[name]
	if !exists {
		st = &workerState{name: name}
		g.state[name] = st
	}
	st.running = true
	g.mu.Unlock()
	metrics.AppWorkerRunning.WithLabelValues(name).Set(1)

	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		// 外层兜底恢复 body 自身 panic（例如 ticker 逻辑异常），避免进程崩溃。
		defer func() {
			if r := recover(); r != nil {
				g.recordResult(name, fmt.Errorf("worker %s panic: %v", name, r))
			}
			g.mu.Lock()
			st.running = false
			g.mu.Unlock()
			metrics.AppWorkerRunning.WithLabelValues(name).Set(0)
		}()
		body(g.ctx)
	}()
}

// invoke 执行单轮业务函数并捕获 panic 转为错误。
func (g *WorkerGroup) invoke(name string, ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("worker %s panic: %v", name, r)
		}
	}()
	return fn(ctx)
}

// recordResult 更新单个任务最近成功时间、失败日志与连续失败次数。
func (g *WorkerGroup) recordResult(name string, err error) {
	g.mu.Lock()
	st, ok := g.state[name]
	if !ok {
		st = &workerState{name: name}
		g.state[name] = st
	}
	if err == nil {
		st.lastSuccess = time.Now()
		st.lastError = nil
		st.consecutiveErrors = 0
	} else {
		st.lastError = err
		st.consecutiveErrors++
	}
	success := st.lastSuccess
	failures := st.consecutiveErrors
	g.mu.Unlock()

	if err == nil {
		metrics.AppWorkerLastSuccess.WithLabelValues(name).Set(float64(success.Unix()))
	}
	metrics.AppWorkerConsecutiveFailures.WithLabelValues(name).Set(float64(failures))
}

// Cancel 取消组内所有后台任务；可重复调用。
func (g *WorkerGroup) Cancel() {
	if g == nil || g.cancel == nil {
		return
	}
	g.stopOnce.Do(g.cancel)
}

// Wait 等待所有已注册任务退出，或直到 ctx 结束；超时返回 ctx.Err()。
func (g *WorkerGroup) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown 先取消全部任务，再在给定 ctx 内等待收敛。
//
// ctx 无 deadline 时会自动套用 waitTimeout，保证调用方不会无限阻塞；
// 超时返回 context.DeadlineExceeded，由调用方决定是否强制继续进程退出。
func (g *WorkerGroup) Shutdown(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.Cancel()
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok && g.waitTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.waitTimeout)
		defer cancel()
	}
	if err := g.Wait(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerShutdownTimeout, err)
	}
	return nil
}

// Snapshots 返回按名称排序的任务健康快照，便于诊断与健康检查。
func (g *WorkerGroup) Snapshots() []WorkerSnapshot {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	out := make([]WorkerSnapshot, 0, len(g.state))
	for _, st := range g.state {
		out = append(out, WorkerSnapshot{
			Name:              st.name,
			Running:           st.running,
			LastSuccess:       st.lastSuccess,
			LastError:         st.lastError,
			ConsecutiveErrors: st.consecutiveErrors,
		})
	}
	g.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Readiness 返回后台任务组的就绪状态，供 /readyz 探针判断实例是否可继续接流量。
//
// 周期任务单轮失败只累计 ConsecutiveErrors 指标用于告警，不会让 readiness 失败，
// 避免下游抖动时把仍可正常处理 RPC 的实例摘出流量；但后台任务协程意外退出
// （Running=false）表示结算/补偿/清理等常驻循环已经失效，此时返回错误提示副本异常。
func (g *WorkerGroup) Readiness() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	stopped := make([]string, 0)
	for name, st := range g.state {
		if !st.running {
			stopped = append(stopped, name)
		}
	}
	g.mu.Unlock()
	if len(stopped) == 0 {
		return nil
	}
	sort.Strings(stopped)
	return fmt.Errorf("background workers not running: %s", strings.Join(stopped, ", "))
}

// ErrWorkerShutdownTimeout 是后台任务收敛超时的哨兵错误，便于 main 日志区分。
var ErrWorkerShutdownTimeout = errors.New("worker shutdown timeout")
