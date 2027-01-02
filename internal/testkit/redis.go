package testkit

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// FakeRedis 是只实现业务实际用到命令的内存版 Redis 替身。
//
// 覆盖分布式锁 SetNX/Eval(del)、配额脚本 Eval(INCR/EXPIRE)、Boss Lua(ZINCRBY)、
// 聊天缓存列表 Pipeline 与 ZSet 查询；Err 非 nil 时所有命令返回该错误，便于模拟
// Redis 故障下的降级路径。字段导出以便测试直接预置锁/缓存或断言写入。
type FakeRedis struct {
	redis.UniversalClient
	Mu       sync.Mutex
	Counters map[string]int64
	Lists    map[string][]string
	KV       map[string]string
	ZSets    map[string]map[string]float64
	Err      error
}

// NewFakeRedis 构造空的内存 Redis。
func NewFakeRedis() *FakeRedis {
	return &FakeRedis{
		Counters: map[string]int64{},
		Lists:    map[string][]string{},
		KV:       map[string]string{},
		ZSets:    map[string]map[string]float64{},
	}
}

// EvalSha 始终返回 NOSCRIPT，让 go-redis 回退到 Eval 执行脚本。
func (f *FakeRedis) EvalSha(ctx context.Context, _ string, _ []string, _ ...interface{}) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	cmd.SetErr(redis.ErrNoScript)
	return cmd
}

// Eval 按脚本内容区分三类 Lua：
// 锁释放脚本（含 del，token 一致才删除）、Boss HP/排行脚本（含 ZINCRBY）、
// 其余按配额 INCR 脚本计数。
func (f *FakeRedis) Eval(ctx context.Context, script string, keys []string, args ...interface{}) *redis.Cmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	cmd := redis.NewCmd(ctx)
	if f.Err != nil {
		cmd.SetErr(f.Err)
		return cmd
	}
	if len(keys) == 0 {
		cmd.SetVal(int64(0))
		return cmd
	}
	if strings.Contains(script, "del") {
		var deleted int64
		if cur, ok := f.KV[keys[0]]; ok && (len(args) == 0 || cur == toString(args[0])) {
			delete(f.KV, keys[0])
			deleted = 1
		}
		cmd.SetVal(deleted)
		return cmd
	}
	if strings.Contains(script, "ZINCRBY") {
		hp, _ := strconv.ParseInt(toString(args[0]), 10, 64)
		damage, _ := strconv.ParseInt(toString(args[1]), 10, 64)
		player := toString(args[3])
		if curRaw, ok := f.KV[keys[0]]; ok {
			if cur, err := strconv.ParseInt(curRaw, 10, 64); err == nil && cur < hp {
				hp = cur
			}
		}
		f.KV[keys[0]] = strconv.FormatInt(hp, 10)
		if damage > 0 {
			if f.ZSets[keys[1]] == nil {
				f.ZSets[keys[1]] = map[string]float64{}
			}
			f.ZSets[keys[1]][player] += float64(damage)
		}
		cmd.SetVal(hp)
		return cmd
	}
	f.Counters[keys[0]]++
	cmd.SetVal(f.Counters[keys[0]])
	return cmd
}

// toString 与 go-redis 的简单参数序列化保持一致，供 fake 脚本读取参数。
func toString(v interface{}) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

// Del 删除指定 key 并返回删除数量。
func (f *FakeRedis) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewIntResult(0, f.Err)
	}
	var n int64
	for _, k := range keys {
		if _, ok := f.Lists[k]; ok {
			delete(f.Lists, k)
			n++
		}
		if _, ok := f.KV[k]; ok {
			delete(f.KV, k)
			n++
		}
		if _, ok := f.ZSets[k]; ok {
			delete(f.ZSets, k)
			n++
		}
	}
	return redis.NewIntResult(n, nil)
}

// Decr 将计数器减一并返回新值。
func (f *FakeRedis) Decr(ctx context.Context, key string) *redis.IntCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewIntResult(0, f.Err)
	}
	f.Counters[key]--
	return redis.NewIntResult(f.Counters[key], nil)
}

// Get 读取字符串 key，不存在时返回 redis.Nil。
func (f *FakeRedis) Get(ctx context.Context, key string) *redis.StringCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewStringResult("", f.Err)
	}
	if v, ok := f.KV[key]; ok {
		return redis.NewStringResult(v, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

// LRange 返回列表区间切片（支持负下标，语义与 Redis 一致）。
func (f *FakeRedis) LRange(ctx context.Context, key string, start, stop int64) *redis.StringSliceCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewStringSliceResult(nil, f.Err)
	}
	items := append([]string(nil), f.Lists[key]...)
	if len(items) == 0 {
		return redis.NewStringSliceResult([]string{}, nil)
	}
	l := int64(len(items))
	if start < 0 {
		start = l + start
	}
	if stop < 0 {
		stop = l + stop
	}
	if start < 0 {
		start = 0
	}
	if stop >= l {
		stop = l - 1
	}
	if start > stop || start >= l {
		return redis.NewStringSliceResult([]string{}, nil)
	}
	return redis.NewStringSliceResult(items[start:stop+1], nil)
}

// SetNX 仅当 key 不存在时写入，用于分布式锁测试。
func (f *FakeRedis) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.BoolCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewBoolResult(false, f.Err)
	}
	if _, ok := f.KV[key]; ok {
		return redis.NewBoolResult(false, nil)
	}
	f.KV[key] = toString(value)
	return redis.NewBoolResult(true, nil)
}

// ZRevRangeWithScores 按分数倒序、成员字典序升序返回区间成员。
func (f *FakeRedis) ZRevRangeWithScores(ctx context.Context, key string, start, stop int64) *redis.ZSliceCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return redis.NewZSliceCmdResult(nil, f.Err)
	}
	zset := f.ZSets[key]
	members := make([]string, 0, len(zset))
	for m := range zset {
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool {
		if zset[members[i]] != zset[members[j]] {
			return zset[members[i]] > zset[members[j]]
		}
		return members[i] < members[j]
	})
	result := make([]redis.Z, 0, len(members))
	for _, m := range members {
		result = append(result, redis.Z{Score: zset[m], Member: m})
	}
	if start < 0 {
		start = 0
	}
	if int(start) >= len(result) || start > stop {
		return redis.NewZSliceCmdResult([]redis.Z{}, nil)
	}
	end := stop
	if int(end) >= len(result) {
		end = int64(len(result) - 1)
	}
	return redis.NewZSliceCmdResult(result[start:end+1], nil)
}

// ZAdd 写入/覆盖 ZSet 成员，用于验证不应存在的排行榜写路径。
func (f *FakeRedis) ZAdd(ctx context.Context, key string, members ...redis.Z) *redis.IntCmd {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	cmd := redis.NewIntCmd(ctx)
	if f.Err != nil {
		cmd.SetErr(f.Err)
		return cmd
	}
	if f.ZSets[key] == nil {
		f.ZSets[key] = map[string]float64{}
	}
	var added int64
	for _, m := range members {
		member := fmt.Sprint(m.Member)
		if _, ok := f.ZSets[key][member]; !ok {
			added++
		}
		f.ZSets[key][member] = m.Score
	}
	cmd.SetVal(added)
	return cmd
}

// Pipeline 返回立即执行的简易管道，用于聊天缓存写入命令断言。
func (f *FakeRedis) Pipeline() redis.Pipeliner {
	return &fakePipeliner{r: f}
}

// fakePipeliner 让缓存写入命令立即落到 FakeRedis，Exec 仅返回 nil。
type fakePipeliner struct {
	redis.Pipeliner
	r *FakeRedis
}

// RPush 向列表追加元素。
func (p *fakePipeliner) RPush(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	p.r.Mu.Lock()
	defer p.r.Mu.Unlock()
	if p.r.Err != nil {
		return redis.NewIntResult(0, p.r.Err)
	}
	for _, v := range values {
		p.r.Lists[key] = append(p.r.Lists[key], toString(v))
	}
	return redis.NewIntResult(int64(len(p.r.Lists[key])), nil)
}

// LTrim 裁剪列表区间。
func (p *fakePipeliner) LTrim(ctx context.Context, key string, start, stop int64) *redis.StatusCmd {
	p.r.Mu.Lock()
	defer p.r.Mu.Unlock()
	if p.r.Err != nil {
		return redis.NewStatusResult("", p.r.Err)
	}
	items := p.r.Lists[key]
	l := int64(len(items))
	if start < 0 {
		start = l + start
	}
	if start < 0 {
		start = 0
	}
	if stop < 0 {
		stop = l + stop
	}
	if start > stop || start >= l {
		p.r.Lists[key] = nil
	} else {
		if stop >= l {
			stop = l - 1
		}
		p.r.Lists[key] = items[start : stop+1]
	}
	return redis.NewStatusResult("OK", nil)
}

// Expire 在内存 fake 中无需真正过期，直接返回成功。
func (p *fakePipeliner) Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	if p.r.Err != nil {
		return redis.NewBoolResult(false, p.r.Err)
	}
	return redis.NewBoolResult(true, nil)
}

// Exec 返回 nil 错误；各命令执行结果已直接落到 FakeRedis。
func (p *fakePipeliner) Exec(ctx context.Context) ([]redis.Cmder, error) {
	return nil, nil
}
