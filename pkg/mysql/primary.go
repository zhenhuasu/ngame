package mysql

import (
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// Primary 返回强制走主库的 gorm 会话，用于强一致读（写后立即可见）。
//
// 配置了 ReadDSN 时 gorm dbresolver 会把事务外的普通 SELECT 路由到只读副本，
// 主从延迟会导致刚写入的余额/订单状态/幂等计数读不到；敏感查询通过本函数附加
// dbresolver.Write 子句强制命中主库。未配置副本时该子句无副作用，调用方可无感使用。
//
// DATA-2 强一致读清单（必须走本函数，其余读默认允许副本最终一致）：
//   - wallet：账户余额 GetBalance（充值/扣款/幂等重复请求立即读最新余额）；
//   - payment/shop：订单 GetOrder/GetOrderByBiz、订单列表/退款记录（支付回调与发货状态立即可见）；
//   - inventory/player：道具数量、防御塔等级、玩家资料/关卡进度/奖励领取与签到记录
//     （扣减/升级/领取后同一请求或紧邻请求需要看到结果）；
//   - account：设备号/用户名/ID 查账号（注册、登录、封禁/解锁与登录锁状态校验）；
//   - config：当前版本、版本发布记录、关卡/塔/商品/道具等配置（后台发布后立即生效）；
//   - mail：个人/全服邮件领取状态（幂等领取与重复领取校验）；
//   - arena：赛季、挑战、当日次数、积分 GetRating、自身排名 CountHigherRating、
//     结算流水/发奖状态（积分结算后立即读自身积分与名次）；排行榜列表 ListRatings
//     允许读副本（展示型最终一致）；
//   - social：好友关系/申请/赠送计数、公会与成员、Boss 挑战/伤害/奖励、助力次数、
//     举报记录（幂等与每日上限校验依赖刚写入的计数）以及与这些写入同请求的查询。
//
// 允许走副本的展示型读：邮件列表、背包/塔列表、好友/公会展示列表、竞技场排行榜 TopN、
// 挑战/战报历史等；这些读在延迟窗口内允许短暂旧值，不影响资金与幂等正确性。
func Primary(db *gorm.DB) *gorm.DB {
	if db == nil {
		return nil
	}
	return db.Clauses(dbresolver.Write)
}
