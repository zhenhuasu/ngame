package engine

// Rand 是确定性伪随机数生成器（xorshift64*）。
//
// 不使用 math/rand 的全局源，因为其内部状态会受调用顺序影响且不同 Go 版本可能变化。
// 这里的状态完全由 seed 决定，保证客户端与服务端重放时序列一致。
type Rand struct {
	s uint64
}

// NewRand 用 seed 构造随机源。seed 为 0 时替换为一个非零常量，
// 因为 xorshift 的零状态会永久停留在零。
func NewRand(seed uint64) *Rand {
	if seed == 0 {
		seed = 0x9E3779B97F4A7C15
	}
	return &Rand{s: seed}
}

// Next 返回下一个 64 位随机值。
func (r *Rand) Next() uint64 {
	x := r.s
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.s = x
	return x * 2685821657736338717
}

// Intn 返回 [0, n) 内的随机整数。n <= 0 时返回 0。
func (r *Rand) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.Next() % uint64(n))
}
