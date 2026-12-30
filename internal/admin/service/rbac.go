package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
)

// 管理端权限点。网关做路由级权限校验，admin 服务对携带 operator_id 的会话请求做二次校验，
// 防止绕过网关直接调用内部 gRPC 时越权。
const (
	permAll            = "*"
	permPlayerRead     = "player:read"
	permPlayerReward   = "player:reward"
	permPlayerMail     = "player:mail"
	permPlayerAccount  = "player:account"
	permAuditRead      = "audit:read"
	permAuditExport    = "audit:export"
	permRBACManage     = "rbac:manage"
	permApprovalRead   = "approval:read"
	permApprovalReview = "approval:review"
	permOrderRead      = "order:read"
	permOrderClose     = "order:close"
	permOrderRefund    = "order:refund"
	permConfigRead     = "config:read"
	permConfigWrite    = "config:write"
	permOpsRead        = "ops:read"
	permOpsWrite       = "ops:write"
	// 社交治理权限：查看社交列表/举报/Boss 与执行删除、系统广播、Boss 创建结算等写操作。
	permSocialRead  = "social:read"
	permSocialWrite = "social:write"
)

// builtinAdminRoles 定义内置角色与权限点。
//
// super_admin 使用通配权限 "*" 作为最高权限；其余角色遵循最小权限：
// 运营可发起业务操作与配置发布但需要审批员复核，审批员不能执行高风险写操作。
var builtinAdminRoles = []model.AdminRole{
	{Code: "super_admin", Name: "超级管理员", Description: "拥有全部权限，可管理管理员账号与角色"},
	{Code: "admin", Name: "平台管理员", Description: "拥有除通配外的全部管理与业务权限"},
	{Code: "operator", Name: "运营", Description: "可执行玩家/订单/配置操作，大额与高风险操作需审批"},
	{Code: "reviewer", Name: "审批员", Description: "可查看与审批大额操作、配置变更，不直接执行写操作"},
	{Code: "support", Name: "客服", Description: "可查看玩家与订单并关闭未支付订单"},
	{Code: "ops", Name: "运维", Description: "可查看风险/在线状态并执行赛季等运维操作"},
}

var builtinRolePermissions = map[string][]string{
	"super_admin": {permAll},
	"admin": {
		permPlayerRead, permPlayerReward, permPlayerMail, permPlayerAccount,
		permAuditRead, permAuditExport, permApprovalRead, permApprovalReview,
		permOrderRead, permOrderClose, permOrderRefund,
		permConfigRead, permConfigWrite, permOpsRead, permOpsWrite,
		permSocialRead, permSocialWrite,
	},
	"operator": {
		permPlayerRead, permPlayerReward, permPlayerMail, permPlayerAccount,
		permAuditRead, permApprovalRead,
		permOrderRead, permOrderClose, permOrderRefund,
		permConfigRead, permConfigWrite, permOpsRead,
		permSocialRead, permSocialWrite,
	},
	"reviewer": {
		permPlayerRead, permAuditRead, permAuditExport, permApprovalRead, permApprovalReview,
		permOrderRead, permConfigRead, permSocialRead,
	},
	"support": {
		permPlayerRead, permAuditRead, permApprovalRead,
		permOrderRead, permOrderClose, permConfigRead, permOpsRead,
		permSocialRead,
	},
	"ops": {
		permPlayerRead, permAuditRead, permOpsRead, permOpsWrite,
		permSocialRead,
	},
}

// InitRBAC 幂等初始化内置角色与权限点，供 cmd/admin 启动时调用。
func (s *Service) InitRBAC(ctx context.Context) error {
	return s.repo.SeedAdminRoles(ctx, builtinAdminRoles, builtinRolePermissions)
}

// BootstrapAdmin 在配置了初始管理员用户名与密码时创建首个 super_admin。
//
// 账号已存在时直接跳过，保证重启幂等且不会覆盖运营后续修改的密码或禁用状态。
func (s *Service) BootstrapAdmin(ctx context.Context, username, password string) error {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)
	if username == "" || password == "" {
		return nil
	}
	if err := validateAdminUsername(username); err != nil {
		return err
	}
	if err := validateAdminPassword(password); err != nil {
		return err
	}
	existing, err := s.repo.GetAdminUserByUsername(ctx, username)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	hash, err := hashAdminPassword(password)
	if err != nil {
		return err
	}
	now := time.Now()
	user := &model.AdminUser{
		Username: username, PasswordHash: hash, DisplayName: username,
		Status: "active", TokenVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateAdminUser(ctx, user, []string{"super_admin"}); err != nil &&
		!errors.Is(err, repo.ErrAdminUsernameExists) {
		return err
	}
	s.logger.Info("bootstrap admin created", zap.String("username", username))
	return nil
}

// validateAdminUsername 校验管理员用户名：3~64 字节，允许字母数字与 ._-。
func validateAdminUsername(username string) error {
	if len(username) < 3 || len(username) > 64 {
		return status.Error(codes.InvalidArgument, "username length must be between 3 and 64")
	}
	for _, r := range username {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return status.Error(codes.InvalidArgument, "username contains invalid character")
		}
	}
	return nil
}

// validateAdminPassword 校验密码长度（bcrypt 限制最长 72 字节）。
func validateAdminPassword(password string) error {
	if len(password) < 8 || len(password) > 72 {
		return status.Error(codes.InvalidArgument, "password length must be between 8 and 72 bytes")
	}
	return nil
}

// hashAdminPassword 生成 bcrypt 密码哈希。
func hashAdminPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// hashAdminToken 计算会话 token 的 SHA-256 哈希；数据库只保存哈希，不落明文。
func hashAdminToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// newAdminToken 生成 256 位随机会话 token 及其 SHA-256 哈希。
func newAdminToken() (token, hash string, err error) {
	buf := make([]byte, 32)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(buf)
	return token, hashAdminToken(token), nil
}

// newApprovalID 生成不可猜测的审批单号。
func newApprovalID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "AP" + strings.ToUpper(hex.EncodeToString(buf)), nil
}

// hasPermission 判断权限集合是否包含目标权限；"*" 表示全部权限。
func hasPermission(perms []string, required string) bool {
	for _, p := range perms {
		if p == permAll || p == required {
			return true
		}
	}
	return false
}

// authorizeMeta 对会话管理员做服务端权限校验；operator_id=0 视为静态 break-glass token 或内部调用放行。
func (s *Service) authorizeMeta(ctx context.Context, meta *adminv1.AuditMeta, required string) error {
	if meta == nil || meta.GetOperatorId() <= 0 {
		return nil
	}
	user, err := s.repo.GetAdminUserByID(ctx, meta.GetOperatorId())
	if err != nil {
		s.logger.Error("load admin for authorize", zap.Int64("admin_id", meta.GetOperatorId()), zap.Error(err))
		return status.Error(codes.Internal, "authorize failed")
	}
	if user == nil || user.Status != "active" {
		return status.Error(codes.Unauthenticated, "admin session invalid")
	}
	if strings.TrimSpace(meta.GetOperator()) != "" && meta.GetOperator() != user.Username {
		return status.Error(codes.Unauthenticated, "admin identity mismatch")
	}
	roles, err := s.repo.GetAdminUserRoles(ctx, user.ID)
	if err != nil {
		return status.Error(codes.Internal, "authorize failed")
	}
	perms, err := s.repo.GetAdminRolePermissions(ctx, roles)
	if err != nil {
		return status.Error(codes.Internal, "authorize failed")
	}
	if !hasPermission(perms, required) {
		return status.Errorf(codes.PermissionDenied, "permission %s required", required)
	}
	return nil
}

// buildAdminProfile 组装管理员资料、角色与权限集合。
func (s *Service) buildAdminProfile(ctx context.Context, user *model.AdminUser, expiresAt int64) (*adminv1.AdminProfile, error) {
	roles, err := s.repo.GetAdminUserRoles(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	perms, err := s.repo.GetAdminRolePermissions(ctx, roles)
	if err != nil {
		return nil, err
	}
	if roles == nil {
		roles = []string{}
	}
	if perms == nil {
		perms = []string{}
	}
	return &adminv1.AdminProfile{
		Id:          user.ID,
		Username:    user.Username,
		DisplayName: user.DisplayName,
		Status:      user.Status,
		Roles:       roles,
		Permissions: perms,
		ExpiresAt:   expiresAt,
	}, nil
}

// AdminLogin 校验用户名密码并签发管理员会话 token；数据库仅保存 token 哈希。
func (s *Service) AdminLogin(ctx context.Context, req *adminv1.AdminLoginRequest) (*adminv1.AdminLoginReply, error) {
	username := strings.TrimSpace(req.GetUsername())
	password := req.GetPassword()
	meta := &adminv1.AuditMeta{Operator: username, ClientIp: strings.TrimSpace(req.GetClientIp())}
	if username == "" || password == "" {
		s.recordAction(ctx, meta, "admin_login", "admin_user", 0, map[string]any{"username": username},
			status.Error(codes.Unauthenticated, "invalid username or password"))
		return nil, status.Error(codes.Unauthenticated, "invalid username or password")
	}
	user, err := s.repo.GetAdminUserByUsername(ctx, username)
	if err != nil {
		s.logger.Error("query admin for login", zap.Error(err))
		return nil, status.Error(codes.Internal, "login failed")
	}
	invalid := status.Error(codes.Unauthenticated, "invalid username or password")
	if user == nil {
		// 对不存在的账号也执行一次 bcrypt 比较，降低通过响应时延枚举用户名的风险。
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$7EqJtq98hPqEX7fNZaFWoO5E1hXh1sV1rJ1lQ3S4x1m2m8P0e5t2u"), []byte(password))
		s.recordAction(ctx, meta, "admin_login", "admin_user", 0, map[string]any{"username": username}, invalid)
		return nil, invalid
	}
	meta.OperatorId = user.ID
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil || user.Status != "active" {
		s.recordAction(ctx, meta, "admin_login", "admin_user", user.ID, map[string]any{"username": username}, invalid)
		return nil, invalid
	}
	token, tokenHash, err := newAdminToken()
	if err != nil {
		return nil, status.Error(codes.Internal, "create session failed")
	}
	now := time.Now()
	expires := now.Add(s.policy.sessionTTL)
	sess := &model.AdminSession{
		TokenHash: tokenHash, AdminUserID: user.ID, ExpiresAt: expires,
		ClientIP: strings.TrimSpace(req.GetClientIp()), UserAgent: "",
		CreatedAt: now,
	}
	if err := s.repo.CreateAdminSession(ctx, sess); err != nil {
		s.logger.Error("create admin session", zap.Error(err))
		return nil, status.Error(codes.Internal, "create session failed")
	}
	_ = s.repo.UpdateAdminLastLogin(ctx, user.ID, now.Unix())
	profile, err := s.buildAdminProfile(ctx, user, expires.Unix())
	if err != nil {
		return nil, status.Error(codes.Internal, "load profile failed")
	}
	s.recordAction(ctx, meta, "admin_login", "admin_user", user.ID, map[string]any{"username": username}, nil)
	return &adminv1.AdminLoginReply{Token: token, ExpiresAt: expires.Unix(), Profile: profile}, nil
}

// AdminLogout 撤销当前管理员会话；重复登出幂等返回 ok。
func (s *Service) AdminLogout(ctx context.Context, req *adminv1.AdminLogoutRequest) (*adminv1.AdminLogoutReply, error) {
	token := strings.TrimSpace(req.GetToken())
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "token required")
	}
	tokenHash := hashAdminToken(token)
	now := time.Now()
	var sess *model.AdminSession
	if s.repo != nil {
		sess, _ = s.repo.GetAdminSession(ctx, tokenHash)
	}
	if err := s.repo.RevokeAdminSession(ctx, tokenHash, now); err != nil {
		s.logger.Error("revoke admin session", zap.Error(err))
		return nil, status.Error(codes.Internal, "logout failed")
	}
	meta := req.GetAudit()
	if meta == nil {
		meta = &adminv1.AuditMeta{}
	}
	if sess != nil {
		meta.OperatorId = sess.AdminUserID
		// 登出审计以会话实际归属人为准，避免调用方仅传 break-glass 身份时丢失真实操作人用户名。
		if user, uerr := s.repo.GetAdminUserByID(ctx, sess.AdminUserID); uerr == nil && user != nil {
			meta.Operator = user.Username
		}
	}
	s.recordAction(ctx, meta, "admin_logout", "admin_session", 0, map[string]any{}, nil)
	return &adminv1.AdminLogoutReply{Ok: true}, nil
}

// verifyAdminToken 校验 token 对应会话是否有效并返回管理员资料。
func (s *Service) verifyAdminToken(ctx context.Context, token string) (*adminv1.AdminProfile, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, status.Error(codes.Unauthenticated, "admin token required")
	}
	sess, err := s.repo.GetAdminSession(ctx, hashAdminToken(token))
	if err != nil {
		s.logger.Error("query admin session", zap.Error(err))
		return nil, status.Error(codes.Internal, "verify session failed")
	}
	if sess == nil || sess.RevokedAt != nil || !sess.ExpiresAt.After(time.Now()) {
		return nil, status.Error(codes.Unauthenticated, "admin session invalid or expired")
	}
	user, err := s.repo.GetAdminUserByID(ctx, sess.AdminUserID)
	if err != nil {
		return nil, status.Error(codes.Internal, "verify session failed")
	}
	if user == nil || user.Status != "active" {
		return nil, status.Error(codes.Unauthenticated, "admin account disabled")
	}
	profile, err := s.buildAdminProfile(ctx, user, sess.ExpiresAt.Unix())
	if err != nil {
		return nil, status.Error(codes.Internal, "load profile failed")
	}
	return profile, nil
}

// VerifyAdminSession 供网关管理员认证中间件校验会话 token 并获取权限集合。
func (s *Service) VerifyAdminSession(ctx context.Context, req *adminv1.VerifyAdminSessionRequest) (*adminv1.AdminProfile, error) {
	return s.verifyAdminToken(ctx, req.GetToken())
}

// GetAdminMe 返回当前 token 对应的管理员资料。
func (s *Service) GetAdminMe(ctx context.Context, req *adminv1.GetAdminMeRequest) (*adminv1.AdminProfile, error) {
	return s.verifyAdminToken(ctx, req.GetToken())
}

// normalizeRoleCodes 去重并校验角色编码全部存在。
func (s *Service) normalizeRoleCodes(ctx context.Context, raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		code := strings.TrimSpace(r)
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	if len(out) == 0 {
		return nil, status.Error(codes.InvalidArgument, "roles required")
	}
	existing, err := s.repo.GetAdminRolesByCodes(ctx, out)
	if err != nil {
		return nil, status.Error(codes.Internal, "query roles failed")
	}
	for _, code := range out {
		if _, ok := existing[code]; !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unknown role %s", code)
		}
	}
	return out, nil
}

// ListAdmins 返回管理员列表（含角色与权限集合）。
func (s *Service) ListAdmins(ctx context.Context, req *adminv1.ListAdminsRequest) (*adminv1.ListAdminsReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permRBACManage); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListAdminUsers(ctx, normalizeLimit(req.GetLimit()))
	if err != nil {
		return nil, status.Error(codes.Internal, "list admins failed")
	}
	ids := make([]int64, 0, len(rows))
	for _, u := range rows {
		ids = append(ids, u.ID)
	}
	rolesMap, err := s.repo.GetAdminUserRolesMap(ctx, ids)
	if err != nil {
		return nil, status.Error(codes.Internal, "list admin roles failed")
	}
	rolePerms, err := s.repo.GetAdminRolePermissionsMap(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, "list role permissions failed")
	}
	reply := &adminv1.ListAdminsReply{Admins: make([]*adminv1.AdminProfile, 0, len(rows))}
	for _, u := range rows {
		roles := rolesMap[u.ID]
		if roles == nil {
			roles = []string{}
		}
		permSet := make(map[string]struct{})
		for _, code := range roles {
			for _, p := range rolePerms[code] {
				permSet[p] = struct{}{}
			}
		}
		perms := make([]string, 0, len(permSet))
		for p := range permSet {
			perms = append(perms, p)
		}
		reply.Admins = append(reply.Admins, &adminv1.AdminProfile{
			Id: u.ID, Username: u.Username, DisplayName: u.DisplayName, Status: u.Status,
			Roles: roles, Permissions: perms,
		})
	}
	return reply, nil
}

// CreateAdmin 创建管理员账号并绑定角色；要求调用方具备 rbac:manage。
func (s *Service) CreateAdmin(ctx context.Context, req *adminv1.CreateAdminRequest) (*adminv1.AdminProfile, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permRBACManage); err != nil {
		return nil, err
	}
	username := strings.TrimSpace(req.GetUsername())
	params := map[string]any{"username": username, "roles": req.GetRoles()}
	fail := func(err error) (*adminv1.AdminProfile, error) {
		s.recordAction(ctx, meta, "create_admin", "admin_user", 0, params, err)
		return nil, err
	}
	if err := validateAdminUsername(username); err != nil {
		return fail(err)
	}
	if err := validateAdminPassword(req.GetPassword()); err != nil {
		return fail(err)
	}
	roles, err := s.normalizeRoleCodes(ctx, req.GetRoles())
	if err != nil {
		return fail(err)
	}
	hash, err := hashAdminPassword(req.GetPassword())
	if err != nil {
		return fail(status.Error(codes.Internal, "hash password failed"))
	}
	now := time.Now()
	display := strings.TrimSpace(req.GetDisplayName())
	if display == "" {
		display = username
	}
	if len(display) > 64 {
		return fail(status.Error(codes.InvalidArgument, "display_name too long"))
	}
	user := &model.AdminUser{
		Username: username, PasswordHash: hash, DisplayName: display,
		Status: "active", TokenVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateAdminUser(ctx, user, roles); err != nil {
		if errors.Is(err, repo.ErrAdminUsernameExists) {
			return fail(status.Error(codes.AlreadyExists, "username already exists"))
		}
		return fail(status.Error(codes.Internal, "create admin failed"))
	}
	profile, err := s.buildAdminProfile(ctx, user, 0)
	if err != nil {
		return fail(status.Error(codes.Internal, "load profile failed"))
	}
	s.recordAction(ctx, meta, "create_admin", "admin_user", user.ID, params, nil)
	return profile, nil
}

// loadAdminForManage 读取目标管理员；不存在返回 NotFound。
func (s *Service) loadAdminForManage(ctx context.Context, id int64) (*model.AdminUser, error) {
	if id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "admin_id required")
	}
	user, err := s.repo.GetAdminUserByID(ctx, id)
	if err != nil {
		return nil, status.Error(codes.Internal, "query admin failed")
	}
	if user == nil {
		return nil, status.Error(codes.NotFound, "admin not found")
	}
	return user, nil
}

// SetAdminStatus 启用/禁用管理员；禁用时立即撤销该管理员全部会话。
func (s *Service) SetAdminStatus(ctx context.Context, req *adminv1.SetAdminStatusRequest) (*adminv1.AdminProfile, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permRBACManage); err != nil {
		return nil, err
	}
	targetID := req.GetAdminId()
	statusValue := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	params := map[string]any{"admin_id": targetID, "status": statusValue}
	fail := func(err error) (*adminv1.AdminProfile, error) {
		s.recordAction(ctx, meta, "set_admin_status", "admin_user", targetID, params, err)
		return nil, err
	}
	if statusValue != "active" && statusValue != "disabled" {
		return fail(status.Error(codes.InvalidArgument, "status must be active or disabled"))
	}
	user, err := s.loadAdminForManage(ctx, targetID)
	if err != nil {
		return fail(err)
	}
	now := time.Now()
	if err := s.repo.SetAdminStatusGuarded(ctx, user.ID, statusValue, now); err != nil {
		if errors.Is(err, repo.ErrLastSuperAdmin) {
			return fail(status.Error(codes.FailedPrecondition, "cannot remove last active super_admin"))
		}
		return fail(status.Error(codes.Internal, "update admin status failed"))
	}
	if statusValue == "disabled" {
		if err := s.repo.RevokeAllAdminSessions(ctx, user.ID, now); err != nil {
			s.logger.Error("revoke sessions after disable", zap.Int64("admin_id", user.ID), zap.Error(err))
		}
	}
	user.Status = statusValue
	profile, err := s.buildAdminProfile(ctx, user, 0)
	if err != nil {
		return fail(status.Error(codes.Internal, "load profile failed"))
	}
	s.recordAction(ctx, meta, "set_admin_status", "admin_user", user.ID, params, nil)
	return profile, nil
}

// SetAdminRoles 覆盖管理员角色集合；角色变更后撤销会话强制重新登录以刷新权限。
func (s *Service) SetAdminRoles(ctx context.Context, req *adminv1.SetAdminRolesRequest) (*adminv1.AdminProfile, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permRBACManage); err != nil {
		return nil, err
	}
	targetID := req.GetAdminId()
	params := map[string]any{"admin_id": targetID, "roles": req.GetRoles()}
	fail := func(err error) (*adminv1.AdminProfile, error) {
		s.recordAction(ctx, meta, "set_admin_roles", "admin_user", targetID, params, err)
		return nil, err
	}
	user, err := s.loadAdminForManage(ctx, targetID)
	if err != nil {
		return fail(err)
	}
	roles, err := s.normalizeRoleCodes(ctx, req.GetRoles())
	if err != nil {
		return fail(err)
	}
	if err := s.repo.SetAdminRolesGuarded(ctx, user.ID, roles); err != nil {
		if errors.Is(err, repo.ErrLastSuperAdmin) {
			return fail(status.Error(codes.FailedPrecondition, "cannot remove last active super_admin"))
		}
		return fail(status.Error(codes.Internal, "update roles failed"))
	}
	_ = s.repo.RevokeAllAdminSessions(ctx, user.ID, time.Now())
	profile, err := s.buildAdminProfile(ctx, user, 0)
	if err != nil {
		return fail(status.Error(codes.Internal, "load profile failed"))
	}
	s.recordAction(ctx, meta, "set_admin_roles", "admin_user", user.ID, params, nil)
	return profile, nil
}

// ResetAdminPassword 重置管理员密码并撤销其全部会话。
func (s *Service) ResetAdminPassword(ctx context.Context, req *adminv1.ResetAdminPasswordRequest) (*adminv1.AdminActionReply, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permRBACManage); err != nil {
		return nil, err
	}
	targetID := req.GetAdminId()
	params := map[string]any{"admin_id": targetID}
	fail := func(err error) (*adminv1.AdminActionReply, error) {
		s.recordAction(ctx, meta, "reset_admin_password", "admin_user", targetID, params, err)
		return nil, err
	}
	user, err := s.loadAdminForManage(ctx, targetID)
	if err != nil {
		return fail(err)
	}
	if err := validateAdminPassword(req.GetPassword()); err != nil {
		return fail(err)
	}
	hash, err := hashAdminPassword(req.GetPassword())
	if err != nil {
		return fail(status.Error(codes.Internal, "hash password failed"))
	}
	now := time.Now()
	if err := s.repo.UpdateAdminPasswordHash(ctx, user.ID, hash, now); err != nil {
		return fail(status.Error(codes.Internal, "update password failed"))
	}
	if err := s.repo.RevokeAllAdminSessions(ctx, user.ID, now); err != nil {
		s.logger.Error("revoke sessions after password reset", zap.Int64("admin_id", user.ID), zap.Error(err))
	}
	s.recordAction(ctx, meta, "reset_admin_password", "admin_user", user.ID, params, nil)
	return &adminv1.AdminActionReply{Ok: true}, nil
}

// ListAdminRoles 返回全部内置角色及权限点。
func (s *Service) ListAdminRoles(ctx context.Context, req *adminv1.ListAdminRolesRequest) (*adminv1.ListAdminRolesReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permRBACManage); err != nil {
		return nil, err
	}
	roles, err := s.repo.ListAdminRoles(ctx, true)
	if err != nil {
		return nil, status.Error(codes.Internal, "list roles failed")
	}
	permsMap, err := s.repo.GetAdminRolePermissionsMap(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, "list role permissions failed")
	}
	reply := &adminv1.ListAdminRolesReply{Roles: make([]*adminv1.AdminRoleInfo, 0, len(roles))}
	for _, r := range roles {
		perms := permsMap[r.Code]
		if perms == nil {
			perms = []string{}
		}
		reply.Roles = append(reply.Roles, &adminv1.AdminRoleInfo{
			Code: r.Code, Name: r.Name, Description: r.Description, Permissions: perms,
		})
	}
	return reply, nil
}

// AuthorizeAdmin 供其他内部服务对透传的 operator_id 做权限点二次校验。
//
// operator_id<=0 代表静态 break-glass token 或内部调用，按既有约定放行；
// 会话管理员则复用人后台 authorizeMeta 校验账号状态、身份一致与角色权限，
// 权限不足返回 ok=false（而非 gRPC 错误），让调用方统一映射为 PermissionDenied。
func (s *Service) AuthorizeAdmin(ctx context.Context, req *adminv1.AuthorizeAdminRequest) (*adminv1.AuthorizeAdminReply, error) {
	if req.GetOperatorId() <= 0 {
		return &adminv1.AuthorizeAdminReply{Ok: true}, nil
	}
	perm := strings.TrimSpace(req.GetPermission())
	if perm == "" {
		return nil, status.Error(codes.InvalidArgument, "permission required")
	}
	meta := &adminv1.AuditMeta{OperatorId: req.GetOperatorId(), Operator: req.GetOperator()}
	if err := s.authorizeMeta(ctx, meta, perm); err != nil {
		if status.Code(err) == codes.PermissionDenied {
			return &adminv1.AuthorizeAdminReply{Ok: false}, nil
		}
		return nil, err
	}
	return &adminv1.AuthorizeAdminReply{Ok: true}, nil
}
