package model

import "time"

// AdminUser 是管理后台个人账号（global keyspace）。
//
// 密码仅保存 bcrypt 哈希；禁用账号、改密或重置密码时通过撤销/失效会话立即生效。
// token_version 预留给后续会话版本控制，阶段 B 使用 admin_session.revoked_at 精准撤销。
type AdminUser struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	Username     string    `gorm:"column:username;size:64;uniqueIndex;not null"`
	PasswordHash string    `gorm:"column:password_hash;size:255;not null"`
	DisplayName  string    `gorm:"column:display_name;size:64;not null;default:''"`
	Status       string    `gorm:"column:status;size:16;not null;default:'active';index"`
	TokenVersion int64     `gorm:"column:token_version;not null;default:1"`
	LastLoginAt  int64     `gorm:"column:last_login_at;not null;default:0"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

// TableName 指定管理员账号表名。
func (AdminUser) TableName() string { return "admin_user" }

// AdminRole 是 RBAC 角色定义，内置角色在服务启动时幂等初始化。
type AdminRole struct {
	Code        string `gorm:"column:code;primaryKey;size:32"`
	Name        string `gorm:"column:name;size:64;not null;default:''"`
	Description string `gorm:"column:description;size:255;not null;default:''"`
}

// TableName 指定角色表名。
func (AdminRole) TableName() string { return "admin_role" }

// AdminUserRole 是管理员与角色的多对多关联。
type AdminUserRole struct {
	AdminUserID int64  `gorm:"column:admin_user_id;primaryKey;autoIncrement:false"`
	RoleCode    string `gorm:"column:role_code;primaryKey;size:32"`
}

// TableName 指定管理员角色关联表名。
func (AdminUserRole) TableName() string { return "admin_user_role" }

// AdminRolePermission 是角色与权限点的多对多关联；super_admin 使用通配权限 "*"。
type AdminRolePermission struct {
	RoleCode   string `gorm:"column:role_code;primaryKey;size:32"`
	Permission string `gorm:"column:permission;primaryKey;size:64"`
}

// TableName 指定角色权限关联表名。
func (AdminRolePermission) TableName() string { return "admin_role_permission" }

// AdminSession 是管理员登录会话；仅保存 token SHA-256 哈希，不落库明文 token。
type AdminSession struct {
	TokenHash   string     `gorm:"column:token_hash;primaryKey;size:64"`
	AdminUserID int64      `gorm:"column:admin_user_id;not null;index"`
	ExpiresAt   time.Time  `gorm:"column:expires_at;not null;index"`
	RevokedAt   *time.Time `gorm:"column:revoked_at"`
	ClientIP    string     `gorm:"column:client_ip;size:64;not null;default:''"`
	UserAgent   string     `gorm:"column:user_agent;size:255;not null;default:''"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
}

// TableName 指定管理员会话表名。
func (AdminSession) TableName() string { return "admin_session" }

// Approval 是大额/敏感操作审批单（global keyspace）。
//
// (action, biz_id) 唯一保证同一业务请求只生成一张审批单；payload_json 在申请时冻结，
// 批准/执行阶段只能使用冻结参数与原 biz_id，不能替换金额、目标或配置内容。
type Approval struct {
	ID              int64     `gorm:"primaryKey;autoIncrement:true"`
	ApprovalID      string    `gorm:"column:approval_id;size:64;uniqueIndex;not null"`
	Action          string    `gorm:"column:action;size:64;not null;uniqueIndex:idx_admin_approval_action_biz,priority:1"`
	TargetType      string    `gorm:"column:target_type;size:32;not null;default:''"`
	TargetID        int64     `gorm:"column:target_id;not null;default:0"`
	BizID           string    `gorm:"column:biz_id;size:128;not null;uniqueIndex:idx_admin_approval_action_biz,priority:2"`
	PayloadJSON     string    `gorm:"column:payload_json;type:text"`
	PayloadHash     string    `gorm:"column:payload_hash;size:64;not null;default:''"`
	RequestedBy     string    `gorm:"column:requested_by;size:64;not null;default:''"`
	RequestedByID   int64     `gorm:"column:requested_by_id;not null;default:0"`
	Status          string    `gorm:"column:status;size:16;not null;default:'pending';index"`
	Approver        string    `gorm:"column:approver;size:64;not null;default:''"`
	ApproverID      int64     `gorm:"column:approver_id;not null;default:0"`
	ApprovalComment string    `gorm:"column:approval_comment;size:255;not null;default:''"`
	ExpiresAt       int64     `gorm:"column:expires_at;not null;default:0"`
	ExecutedAt      int64     `gorm:"column:executed_at;not null;default:0"`
	ResultJSON      string    `gorm:"column:result_json;type:text"`
	ErrorMessage    string    `gorm:"column:error_message;size:255;not null;default:''"`
	CreatedAt       time.Time `gorm:"column:created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at"`
}

// TableName 指定审批单表名。
func (Approval) TableName() string { return "admin_approval" }

// 审批单状态。
const (
	ApprovalPending   = "pending"
	ApprovalApproved  = "approved"
	ApprovalExecuted  = "executed"
	ApprovalFailed    = "failed"
	ApprovalRejected  = "rejected"
	ApprovalCancelled = "cancelled"
	ApprovalExpired   = "expired"
)

// ShopRefundRead 是 admin 聚合查询商店退款单的只读投影（player_sharded.shop_refund）。
type ShopRefundRead struct {
	RefundID            string    `gorm:"column:refund_id"`
	OrderID             string    `gorm:"column:order_id"`
	PlayerID            int64     `gorm:"column:player_id"`
	BizID               string    `gorm:"column:biz_id"`
	Amount              int64     `gorm:"column:amount"`
	Currency            string    `gorm:"column:currency"`
	Status              string    `gorm:"column:status"`
	PreviousOrderStatus string    `gorm:"column:previous_order_status"`
	Reason              string    `gorm:"column:reason"`
	Operator            string    `gorm:"column:operator"`
	ApprovalID          string    `gorm:"column:approval_id"`
	RewardRecoveryJSON  string    `gorm:"column:reward_recovery_json"`
	CostJSON            string    `gorm:"column:cost_json"`
	ErrorMessage        string    `gorm:"column:error_message"`
	CreatedAt           time.Time `gorm:"column:created_at"`
	UpdatedAt           time.Time `gorm:"column:updated_at"`
}

// TableName 指定视图表名。
func (ShopRefundRead) TableName() string { return "shop_refund" }

// PaymentRefundRead 是 admin 聚合查询充值退款单的只读投影（global.payment_refund）。
type PaymentRefundRead struct {
	RefundID            string    `gorm:"column:refund_id"`
	OrderID             string    `gorm:"column:order_id"`
	PlayerID            int64     `gorm:"column:player_id"`
	BizID               string    `gorm:"column:biz_id"`
	Amount              int64     `gorm:"column:amount"`
	Status              string    `gorm:"column:status"`
	PreviousOrderStatus string    `gorm:"column:previous_order_status"`
	Reason              string    `gorm:"column:reason"`
	Operator            string    `gorm:"column:operator"`
	ApprovalID          string    `gorm:"column:approval_id"`
	WalletRefunded      bool      `gorm:"column:wallet_refunded"`
	ChannelRefunded     bool      `gorm:"column:channel_refunded"`
	ChannelRefundID     string    `gorm:"column:channel_refund_id"`
	ItemRecoveryJSON    string    `gorm:"column:item_recovery_json"`
	ErrorMessage        string    `gorm:"column:error_message"`
	CreatedAt           time.Time `gorm:"column:created_at"`
	UpdatedAt           time.Time `gorm:"column:updated_at"`
}

// TableName 指定视图表名。
func (PaymentRefundRead) TableName() string { return "payment_refund" }
