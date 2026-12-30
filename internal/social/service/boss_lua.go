package service

import "github.com/redis/go-redis/v9"

// newBossLua 构造 Boss HP 快照与排行更新的 Lua 脚本。
//
// 拆到独立文件便于审阅脚本逻辑与单测复用 script 对象；脚本参数：
// KEYS[1]=HP key，KEYS[2]=排行 ZSet；ARGV[1]=新的 HP，ARGV[2]=本次伤害，
// ARGV[3]=TTL 秒，ARGV[4]=玩家 ID。
func newBossLua() *redis.Script {
	return redis.NewScript(`
local newhp = tonumber(ARGV[1])
local cur = redis.call('GET', KEYS[1])
local hp = newhp
if cur then
  local curNum = tonumber(cur)
  if curNum and curNum < newhp then hp = curNum end
end
redis.call('SET', KEYS[1], tostring(hp), 'EX', ARGV[3])
if tonumber(ARGV[2]) > 0 then
  redis.call('ZINCRBY', KEYS[2], ARGV[2], ARGV[4])
  redis.call('EXPIRE', KEYS[2], ARGV[3])
end
return hp
`)
}
