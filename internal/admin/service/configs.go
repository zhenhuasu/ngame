package service

import (
	"context"
	"encoding/json"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/admin/model"
	"ngame/pkg/grpcx/errs"
)

// configMaxJSONBytes 与 config 服务侧一致，提前拒绝超大配置避免生成无效审批单。
const configMaxJSONBytes = 256 * 1024

// ListConfigs 分页查询当前生效配置，可按类型过滤。
func (s *Service) ListConfigs(ctx context.Context, req *adminv1.AdminListConfigsRequest) (*adminv1.AdminListConfigsReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permConfigRead); err != nil {
		return nil, err
	}
	if s.cfgAdmin == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	if req.GetOffset() < 0 {
		return nil, status.Error(codes.InvalidArgument, "offset must be non-negative")
	}
	reply, err := s.cfgAdmin.ListConfigs(ctx, &configv1.AdminListConfigsRequest{
		ConfigType: strings.TrimSpace(req.GetConfigType()),
		Limit:      req.GetLimit(),
		Offset:     req.GetOffset(),
	})
	if err != nil {
		return nil, wrapDownstream("list configs", err)
	}
	out := &adminv1.AdminListConfigsReply{Entries: make([]*adminv1.AdminConfigEntry, 0, len(reply.GetEntries()))}
	for _, e := range reply.GetEntries() {
		out.Entries = append(out.Entries, configEntryToAdmin(e))
	}
	return out, nil
}

// GetConfig 查询单个配置项的当前生效内容。
func (s *Service) GetConfig(ctx context.Context, req *adminv1.AdminGetConfigRequest) (*adminv1.AdminConfigEntry, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permConfigRead); err != nil {
		return nil, err
	}
	if s.cfgAdmin == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	configType := strings.TrimSpace(req.GetConfigType())
	configKey := strings.TrimSpace(req.GetConfigKey())
	if configType == "" || configKey == "" {
		return nil, status.Error(codes.InvalidArgument, "config_type and config_key required")
	}
	entry, err := s.cfgAdmin.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: configType, ConfigKey: configKey})
	if err != nil {
		return nil, wrapDownstream("get config", err)
	}
	return configEntryToAdmin(entry), nil
}

// ListConfigVersions 按版本倒序查询配置历史快照，支撑审计与回滚选择目标版本。
func (s *Service) ListConfigVersions(ctx context.Context, req *adminv1.AdminListConfigVersionsRequest) (*adminv1.AdminListConfigVersionsReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permConfigRead); err != nil {
		return nil, err
	}
	if s.cfgAdmin == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	configType := strings.TrimSpace(req.GetConfigType())
	configKey := strings.TrimSpace(req.GetConfigKey())
	if configType == "" || configKey == "" {
		return nil, status.Error(codes.InvalidArgument, "config_type and config_key required")
	}
	if req.GetBeforeVersion() < 0 {
		return nil, status.Error(codes.InvalidArgument, "before_version must be non-negative")
	}
	reply, err := s.cfgAdmin.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{
		ConfigType: configType, ConfigKey: configKey,
		Limit: req.GetLimit(), BeforeVersion: req.GetBeforeVersion(),
	})
	if err != nil {
		return nil, wrapDownstream("list config versions", err)
	}
	out := &adminv1.AdminListConfigVersionsReply{Entries: make([]*adminv1.AdminConfigEntry, 0, len(reply.GetEntries()))}
	for _, e := range reply.GetEntries() {
		out.Entries = append(out.Entries, configEntryToAdmin(e))
	}
	return out, nil
}

// PublishConfig 发布配置新版本；默认强制双人审批，批准后仅使用审批单冻结内容执行。
func (s *Service) PublishConfig(ctx context.Context, req *adminv1.AdminPublishConfigRequest) (*adminv1.AdminConfigPublishResult, error) {
	meta := req.GetAudit()
	configType := strings.TrimSpace(req.GetConfigType())
	configKey := strings.TrimSpace(req.GetConfigKey())
	approvalID := strings.TrimSpace(req.GetApprovalId())
	reason := strings.TrimSpace(req.GetReason())
	params := map[string]any{
		"config_type": configType, "config_key": configKey,
		"expected_version": req.GetExpectedVersion(), "reason": reason,
		"config_bytes": len(req.GetConfigJson()),
	}
	fail := func(err error) (*adminv1.AdminConfigPublishResult, error) {
		s.recordActionWithApproval(ctx, meta, approvalID, "publish_config", "config", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permConfigWrite); err != nil {
		return fail(err)
	}
	if s.cfgAdmin == nil {
		return fail(status.Error(codes.Unavailable, "config service unavailable"))
	}
	if err := validateConfigPublishInput(configType, configKey, req.GetConfigJson(), req.GetExpectedVersion()); err != nil {
		return fail(err)
	}
	effective := configPublishPayload{
		ConfigType: configType, ConfigKey: configKey, ConfigJSON: req.GetConfigJson(),
		ExpectedVersion: req.GetExpectedVersion(), Reason: reason,
	}
	if approvalID == "" && s.policy.configChangeAlways {
		bizID, err := s.configApprovalBizID(ctx, effective)
		if err != nil {
			return fail(err)
		}
		row, _, err := s.createApproval(ctx, meta, actionConfigPublish, "config", 0, bizID, effective)
		if err != nil {
			return fail(err)
		}
		return &adminv1.AdminConfigPublishResult{ApprovalRequired: true, ApprovalId: row.ApprovalID}, nil
	}
	var approval *model.Approval
	if approvalID != "" {
		row, err := s.loadApprovedApproval(ctx, actionConfigPublish, "", approvalID)
		if err != nil {
			return fail(err)
		}
		approval = row
		var payload configPublishPayload
		if err := decodeApprovalPayload(row, &payload); err != nil {
			return fail(err)
		}
		effective = payload
		var saved adminv1.AdminConfigPublishResult
		if approvalExecutedResult(row, &saved) {
			s.recordActionWithApproval(ctx, meta, approvalID, "publish_config", "config", 0, params, nil)
			return &saved, nil
		}
	}
	entry, err := s.cfgAdmin.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType:      effective.ConfigType,
		ConfigKey:       effective.ConfigKey,
		ConfigJson:      effective.ConfigJSON,
		ExpectedVersion: effective.ExpectedVersion,
		Operator:        auditMetaOperator(meta),
		ApprovalId:      approvalID,
		Reason:          effective.Reason,
		RequestId:       auditMetaRequestID(meta),
	})
	if err != nil {
		err = wrapDownstream("publish config", err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return fail(err)
	}
	result := &adminv1.AdminConfigPublishResult{Ok: true, Entry: configEntryToAdmin(entry)}
	if approval != nil {
		result.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, result)
	}
	s.recordActionWithApproval(ctx, meta, approvalID, "publish_config", "config", 0, params, nil)
	return result, nil
}

// RollbackConfig 将历史版本复制为新版本发布；默认强制双人审批，历史快照保持不变。
func (s *Service) RollbackConfig(ctx context.Context, req *adminv1.AdminRollbackConfigRequest) (*adminv1.AdminConfigPublishResult, error) {
	meta := req.GetAudit()
	configType := strings.TrimSpace(req.GetConfigType())
	configKey := strings.TrimSpace(req.GetConfigKey())
	approvalID := strings.TrimSpace(req.GetApprovalId())
	reason := strings.TrimSpace(req.GetReason())
	params := map[string]any{
		"config_type": configType, "config_key": configKey,
		"target_version": req.GetTargetVersion(), "expected_version": req.GetExpectedVersion(),
		"reason": reason,
	}
	fail := func(err error) (*adminv1.AdminConfigPublishResult, error) {
		s.recordActionWithApproval(ctx, meta, approvalID, "rollback_config", "config", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permConfigWrite); err != nil {
		return fail(err)
	}
	if s.cfgAdmin == nil {
		return fail(status.Error(codes.Unavailable, "config service unavailable"))
	}
	if configType == "" || configKey == "" || req.GetTargetVersion() <= 0 || req.GetExpectedVersion() < 0 {
		return fail(status.Error(codes.InvalidArgument, "config_type, config_key, target_version and expected_version invalid"))
	}
	effective := configRollbackPayload{
		ConfigType: configType, ConfigKey: configKey,
		TargetVersion: req.GetTargetVersion(), ExpectedVersion: req.GetExpectedVersion(),
		Reason: reason,
	}
	if approvalID == "" && s.policy.configChangeAlways {
		bizID, err := s.configApprovalBizID(ctx, effective)
		if err != nil {
			return fail(err)
		}
		row, _, err := s.createApproval(ctx, meta, actionConfigRollback, "config", 0, bizID, effective)
		if err != nil {
			return fail(err)
		}
		return &adminv1.AdminConfigPublishResult{ApprovalRequired: true, ApprovalId: row.ApprovalID}, nil
	}
	var approval *model.Approval
	if approvalID != "" {
		row, err := s.loadApprovedApproval(ctx, actionConfigRollback, "", approvalID)
		if err != nil {
			return fail(err)
		}
		approval = row
		var payload configRollbackPayload
		if err := decodeApprovalPayload(row, &payload); err != nil {
			return fail(err)
		}
		effective = payload
		var saved adminv1.AdminConfigPublishResult
		if approvalExecutedResult(row, &saved) {
			s.recordActionWithApproval(ctx, meta, approvalID, "rollback_config", "config", 0, params, nil)
			return &saved, nil
		}
	}
	entry, err := s.cfgAdmin.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType:      effective.ConfigType,
		ConfigKey:       effective.ConfigKey,
		TargetVersion:   effective.TargetVersion,
		ExpectedVersion: effective.ExpectedVersion,
		Operator:        auditMetaOperator(meta),
		ApprovalId:      approvalID,
		Reason:          effective.Reason,
		RequestId:       auditMetaRequestID(meta),
	})
	if err != nil {
		err = wrapDownstream("rollback config", err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return fail(err)
	}
	result := &adminv1.AdminConfigPublishResult{Ok: true, Entry: configEntryToAdmin(entry)}
	if approval != nil {
		result.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, result)
	}
	s.recordActionWithApproval(ctx, meta, approvalID, "rollback_config", "config", 0, params, nil)
	return result, nil
}

// validateConfigPublishInput 做发布前的基础校验：非空、JSON 合法、体积不超限。
// 具体字段级校验由 config 服务在事务前完成，避免 admin 重复维护配置 schema。
func validateConfigPublishInput(configType, configKey, rawJSON string, expectedVersion int32) error {
	if configType == "" || configKey == "" {
		return status.Error(codes.InvalidArgument, "config_type and config_key required")
	}
	if len(rawJSON) == 0 || len(rawJSON) > configMaxJSONBytes {
		return status.Error(codes.InvalidArgument, "config_json required and must be <= 256KB")
	}
	if !json.Valid([]byte(rawJSON)) {
		return status.Error(codes.InvalidArgument, "invalid config_json")
	}
	if expectedVersion < 0 {
		return status.Error(codes.InvalidArgument, "expected_version must be non-negative")
	}
	return nil
}

// configApprovalBizID 用冻结 payload 哈希生成稳定 biz_id。
//
// 相同请求重试命中同一待审批单；参数变化则生成新审批单，避免复用旧审批绕过内容校验。
func (s *Service) configApprovalBizID(ctx context.Context, payload any) (string, error) {
	_, hash, err := approvalPayloadRaw(payload)
	if err != nil {
		return "", errs.Internal(ctx, s.logger, "encode approval payload failed", err)
	}
	return "cfg-" + hash[:40], nil
}

// configEntryToAdmin 将 config 服务条目的公开字段映射到管理端 proto。
func configEntryToAdmin(e *configv1.ConfigEntry) *adminv1.AdminConfigEntry {
	if e == nil {
		return nil
	}
	return &adminv1.AdminConfigEntry{
		ConfigType: e.GetConfigType(),
		ConfigKey:  e.GetConfigKey(),
		Version:    e.GetVersion(),
		ConfigJson: e.GetConfigJson(),
		UpdatedAt:  e.GetUpdatedAt(),
	}
}
