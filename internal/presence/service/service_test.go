package service

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	presencev1 "ngame/api/gen/go/presence/v1"
	"ngame/internal/presence/store"
	"ngame/pkg/config"
)

type heartbeatCall struct {
	region   string
	playerID int64
}

// fakeBackend 是可注入错误的 Redis 存储替身，用于覆盖降级、聚合与查询逻辑。
type fakeBackend struct {
	mu sync.Mutex

	heartbeatErr error
	hbCalls      []heartbeatCall

	snapshot  *store.Snapshot
	loadErr   error
	loadCalls int

	aggregateSnap  *store.Snapshot
	aggregateErr   error
	aggregateCalls int

	saveErr error
	saved   *store.Snapshot

	lockOK    bool
	lockErr   error
	lockCalls int
	released  bool
}

func (f *fakeBackend) Heartbeat(_ context.Context, region string, playerID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hbCalls = append(f.hbCalls, heartbeatCall{region: region, playerID: playerID})
	return f.heartbeatErr
}

func (f *fakeBackend) Aggregate(_ context.Context, _ []string) (*store.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aggregateCalls++
	if f.aggregateErr != nil {
		return nil, f.aggregateErr
	}
	return f.aggregateSnap, nil
}

func (f *fakeBackend) LoadSnapshot(_ context.Context) (*store.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadCalls++
	return f.snapshot, f.loadErr
}

func (f *fakeBackend) SaveSnapshot(_ context.Context, snap *store.Snapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	f.saved = snap
	f.snapshot = snap
	return nil
}

func (f *fakeBackend) AcquireAggregateLock(_ context.Context, _ time.Duration) (func(), bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lockCalls++
	if f.lockErr != nil {
		return nil, false, f.lockErr
	}
	if !f.lockOK {
		return nil, false, nil
	}
	return func() {
		f.mu.Lock()
		f.released = true
		f.mu.Unlock()
	}, true, nil
}

func testConfig(regions ...string) config.PresenceConfig {
	return config.PresenceConfig{
		DefaultRegion:            "region1",
		Regions:                  regions,
		AggregateIntervalSeconds: 5,
		SnapshotRefreshSeconds:   2,
	}
}

// TestNewDefaults 验证未配置 Region 时回退到 local，且默认聚合/刷新/陈旧阈值正确。
func TestNewDefaults(t *testing.T) {
	svc := New(&fakeBackend{}, config.PresenceConfig{}, nil)
	if svc.defaultRegion != "local" || len(svc.regions) != 1 || svc.regions[0] != "local" {
		t.Fatalf("unexpected regions: default=%s regions=%v", svc.defaultRegion, svc.regions)
	}
	if svc.aggregateInterval != 5*time.Second || svc.snapshotRefresh != 2*time.Second || svc.staleAfter != 15*time.Second {
		t.Fatalf("unexpected durations: agg=%v refresh=%v stale=%v", svc.aggregateInterval, svc.snapshotRefresh, svc.staleAfter)
	}
}

// TestHeartbeatResolveRegionAndDegrade 验证心跳 Region 回退、参数校验与 Redis 故障 fail-open。
func TestHeartbeatResolveRegionAndDegrade(t *testing.T) {
	backend := &fakeBackend{}
	svc := New(backend, testConfig("region-a", "region-b"), nil)

	// 合法 Region 统一小写并透传给存储层
	resp, err := svc.Heartbeat(context.Background(), &presencev1.HeartbeatRequest{PlayerId: 42, Region: "REGION-B"})
	if err != nil || !resp.GetRecorded() || !resp.GetOk() {
		t.Fatalf("heartbeat success: resp=%+v err=%v", resp, err)
	}
	if got := backend.hbCalls[len(backend.hbCalls)-1]; got.region != "region-b" || got.playerID != 42 {
		t.Fatalf("unexpected heartbeat call: %+v", got)
	}

	// 非法或不存在的 Region 回退到默认 Region，防止任意值污染 Redis key
	if _, err := svc.Heartbeat(context.Background(), &presencev1.HeartbeatRequest{PlayerId: 43, Region: "bad/region"}); err != nil {
		t.Fatalf("invalid region should fallback: %v", err)
	}
	if got := backend.hbCalls[len(backend.hbCalls)-1]; got.region != "region1" {
		t.Fatalf("expected fallback region1, got %q", got.region)
	}
	if _, err := svc.Heartbeat(context.Background(), &presencev1.HeartbeatRequest{PlayerId: 44, Region: "region-x"}); err != nil {
		t.Fatalf("unknown region should fallback: %v", err)
	}
	if got := backend.hbCalls[len(backend.hbCalls)-1]; got.region != "region1" {
		t.Fatalf("expected fallback region1 for unknown region, got %q", got.region)
	}

	// player_id 非法应返回参数错误
	if _, err := svc.Heartbeat(context.Background(), &presencev1.HeartbeatRequest{PlayerId: 0}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}

	// Redis 写入失败时保持 ok=true 但 recorded=false
	backend.heartbeatErr = errors.New("redis down")
	resp, err = svc.Heartbeat(context.Background(), &presencev1.HeartbeatRequest{PlayerId: 42, Region: "region-a"})
	if err != nil {
		t.Fatalf("degraded heartbeat should not return error: %v", err)
	}
	if !resp.GetOk() || resp.GetRecorded() {
		t.Fatalf("expected degraded ok=true recorded=false, got %+v", resp)
	}
}

// TestGetOnlineSnapshotAndStale 验证在线查询使用快照、标出陈旧数据，并在无快照时返回 0。
func TestGetOnlineSnapshotAndStale(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	backend := &fakeBackend{snapshot: &store.Snapshot{
		Total: 7,
		Regions: map[string]store.RegionStats{
			"region1": {Online: 5, Peak: 10},
		},
		UpdatedAtMs: nowMs,
	}}
	svc := New(backend, testConfig("region1"), nil)

	resp, err := svc.GetOnline(context.Background(), &presencev1.GetOnlineRequest{Region: "region1"})
	if err != nil {
		t.Fatalf("get online: %v", err)
	}
	if resp.GetOnline() != 5 || resp.GetTotalOnline() != 7 || resp.GetPeak() != 10 || resp.GetStale() || resp.GetRegion() != "region1" {
		t.Fatalf("unexpected online reply: %+v", resp)
	}

	// 过期快照必须返回 stale=true，提示调用方数据不再实时
	backend.snapshot = &store.Snapshot{
		Total:       3,
		Regions:     map[string]store.RegionStats{"region1": {Online: 3}},
		UpdatedAtMs: time.Now().Add(-time.Minute).UnixMilli(),
	}
	svc2 := New(backend, testConfig("region1"), nil)
	resp, err = svc2.GetOnline(context.Background(), &presencev1.GetOnlineRequest{Region: "region1"})
	if err != nil {
		t.Fatalf("get stale online: %v", err)
	}
	if !resp.GetStale() || resp.GetOnline() != 3 {
		t.Fatalf("expected stale snapshot with online 3, got %+v", resp)
	}

	// 完全没有快照时返回 0 且 stale=true，不返回 gRPC 错误影响玩家读取
	backend.snapshot = nil
	svc3 := New(backend, testConfig("region1"), nil)
	resp, err = svc3.GetOnline(context.Background(), &presencev1.GetOnlineRequest{})
	if err != nil {
		t.Fatalf("get empty online: %v", err)
	}
	if !resp.GetStale() || resp.GetOnline() != 0 || resp.GetTotalOnline() != 0 || resp.GetRegion() != "region1" {
		t.Fatalf("unexpected empty reply: %+v", resp)
	}
}

// TestGetStatsSorted 验证管理端统计包含全部已配置 Region、按名称排序并汇总总数。
func TestGetStatsSorted(t *testing.T) {
	backend := &fakeBackend{snapshot: &store.Snapshot{
		Total: 12,
		Regions: map[string]store.RegionStats{
			"region-b": {Online: 8, Peak: 20},
			"region-a": {Online: 4, Peak: 9},
		},
		UpdatedAtMs: time.Now().UnixMilli(),
	}}
	cfg := testConfig("region-b", "region-a", "region-c")
	cfg.DefaultRegion = "region-a"
	svc := New(backend, cfg, nil)
	resp, err := svc.GetStats(context.Background(), &presencev1.GetStatsRequest{})
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	names := make([]string, 0, len(resp.GetRegions()))
	for _, r := range resp.GetRegions() {
		names = append(names, r.GetRegion())
	}
	if !sort.StringsAreSorted(names) || len(names) != 3 {
		t.Fatalf("unexpected region order: %v", names)
	}
	if resp.GetTotalOnline() != 12 || resp.GetStale() {
		t.Fatalf("unexpected stats reply: %+v", resp)
	}
}

// TestAggregateOnceLeaderAndFollower 验证聚合选主、成功保存快照与失败保留旧数据。
func TestAggregateOnceLeaderAndFollower(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	aggSnap := &store.Snapshot{
		Total:       1,
		Regions:     map[string]store.RegionStats{"region1": {Online: 1, Peak: 1}},
		UpdatedAtMs: nowMs,
	}
	backend := &fakeBackend{lockOK: true, aggregateSnap: aggSnap}
	svc := New(backend, testConfig("region1"), nil)

	svc.aggregateOnce(context.Background())
	if backend.aggregateCalls != 1 || backend.saved != aggSnap || !backend.released {
		t.Fatalf("leader should aggregate and save: calls=%d saved=%v released=%v", backend.aggregateCalls, backend.saved, backend.released)
	}
	resp, err := svc.GetOnline(context.Background(), &presencev1.GetOnlineRequest{})
	if err != nil || resp.GetOnline() != 1 || resp.GetStale() {
		t.Fatalf("snapshot should be cached after aggregate: resp=%+v err=%v", resp, err)
	}

	// 未抢到锁的副本不执行聚合，避免重复扫描分片
	follower := &fakeBackend{lockOK: false}
	svcFollower := New(follower, testConfig("region1"), nil)
	svcFollower.aggregateOnce(context.Background())
	if follower.aggregateCalls != 0 || follower.saved != nil {
		t.Fatalf("follower should skip aggregate: calls=%d saved=%v", follower.aggregateCalls, follower.saved)
	}

	// 聚合失败不覆盖快照，只计数并告警
	failing := &fakeBackend{lockOK: true, aggregateErr: errors.New("redis error")}
	svcFailing := New(failing, testConfig("region1"), nil)
	svcFailing.aggregateOnce(context.Background())
	if failing.saved != nil || !failing.released {
		t.Fatalf("failed aggregate should not save snapshot: saved=%v released=%v", failing.saved, failing.released)
	}
}

// TestRefreshCachesSnapshot 验证刷新后查询命中本地缓存，不重复访问 Redis。
func TestRefreshCachesSnapshot(t *testing.T) {
	backend := &fakeBackend{snapshot: &store.Snapshot{
		Total:       2,
		Regions:     map[string]store.RegionStats{"region1": {Online: 2, Peak: 2}},
		UpdatedAtMs: time.Now().UnixMilli(),
	}}
	svc := New(backend, testConfig("region1"), nil)
	svc.refreshOnce(context.Background())
	loadsAfterRefresh := backend.loadCalls

	resp, err := svc.GetOnline(context.Background(), &presencev1.GetOnlineRequest{})
	if err != nil || resp.GetOnline() != 2 {
		t.Fatalf("unexpected online reply: resp=%+v err=%v", resp, err)
	}
	if backend.loadCalls != loadsAfterRefresh {
		t.Fatalf("get online should use local cache: loads=%d want=%d", backend.loadCalls, loadsAfterRefresh)
	}
}

// TestSanitizeRegion 验证 Region 字符白名单与默认回退逻辑。
func TestSanitizeRegion(t *testing.T) {
	cases := map[string]string{
		"":                                   "",
		" Region1 ":                          "region1",
		"region-2":                           "region-2",
		"bad/region":                         "",
		"region1:shard":                      "",
		"0123456789012345678901234567890123": "",
	}
	for in, want := range cases {
		if got := sanitizeRegion(in); got != want {
			t.Fatalf("sanitizeRegion(%q)=%q want %q", in, got, want)
		}
	}
}
