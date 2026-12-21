package engine

// isqrt 计算非负整数的平方根（向下取整）。
//
// 使用纯整数牛顿迭代而非 math.Sqrt，彻底规避浮点实现差异带来的不确定性。
func isqrt(n int64) int64 {
	if n <= 0 {
		return 0
	}
	x := n
	y := (x + 1) / 2
	for y < x {
		x = y
		y = (x + n/x) / 2
	}
	return x
}

// distSq 返回两点间距离的平方（定点单位）。比较距离时用平方可避免开方。
func distSq(a, b Point) int64 {
	dx := a.X - b.X
	dy := a.Y - b.Y
	return dx*dx + dy*dy
}
