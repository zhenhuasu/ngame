package redis

import "strings"

// clusterSlotCount 是 Redis Cluster 固定槽位数量。
const clusterSlotCount = 16384

// HashSlot 计算 key 对应的 Redis Cluster 槽位（CRC16-XMODEM 取模 16384）。
//
// 与 Redis 服务端算法一致：若 key 中存在非空的第一个 "{}" 片段，
// 仅对该片段计算槽位（hash tag），用于保证多 key Lua 脚本落在同一 slot。
func HashSlot(key string) int {
	data := hashTagContent(key)
	return int(crc16([]byte(data)) % clusterSlotCount)
}

// SameSlot 判断一组 key 是否落在同一个 Redis Cluster 槽位。
//
// 供多 key 脚本与事务场景做前置校验；空 key 列表视为同槽返回 true。
func SameSlot(keys ...string) bool {
	if len(keys) <= 1 {
		return true
	}
	first := HashSlot(keys[0])
	for _, k := range keys[1:] {
		if HashSlot(k) != first {
			return false
		}
	}
	return true
}

// hashTagContent 提取 Redis Cluster hash tag 规则下的计算片段。
func hashTagContent(key string) string {
	start := strings.IndexByte(key, '{')
	if start < 0 {
		return key
	}
	rest := key[start+1:]
	end := strings.IndexByte(rest, '}')
	if end <= 0 {
		return key
	}
	return rest[:end]
}

// crc16 计算 CRC16-CCITT（多项式 0x1021，初值 0），与 Redis Cluster 槽位算法一致。
func crc16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
