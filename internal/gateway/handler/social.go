package handler

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// protoToMap 将 proto 消息按 proto 字段名（snake_case）转为 JSON 对象，
// 统一输出未填充字段（如空列表/0 值），避免各 handler 重复编写字段映射。
//
// protojson 会把 64 位整数编码为字符串；为与网关既有接口保持数字类型一致，
// 这里按消息描述符递归把 int64/uint64 等字段从字符串还原为 json.Number，
// 既保留完整精度又避免客户端需要兼容两种数值类型。
func protoToMap(msg proto.Message) gin.H {
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(msg)
	if err != nil {
		return gin.H{}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return gin.H{}
	}
	normalizeProtoJSON(msg.ProtoReflect(), decoded)
	out, ok := decoded.(map[string]any)
	if !ok {
		return gin.H{}
	}
	return out
}

// normalizeProtoJSON 递归将 protojson 输出中的 64 位整数字符串转换为 JSON 数字。
func normalizeProtoJSON(msg protoreflect.Message, value any) {
	obj, ok := value.(map[string]any)
	if !ok || !msg.IsValid() {
		return
	}
	fields := msg.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		key := string(fd.Name())
		raw, ok := obj[key]
		if !ok || raw == nil {
			continue
		}
		switch {
		case fd.IsList():
			list, ok := raw.([]any)
			if !ok {
				continue
			}
			if isProtoMessageKind(fd.Kind()) {
				ml := msg.Get(fd).List()
				for j := 0; j < len(list) && j < ml.Len(); j++ {
					normalizeProtoJSON(ml.Get(j).Message(), list[j])
				}
			} else if isProtoInt64Kind(fd.Kind()) {
				for j := range list {
					if s, ok := list[j].(string); ok {
						list[j] = json.Number(s)
					}
				}
			}
		case fd.IsMap():
			mp, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			valueKind := fd.MapValue().Kind()
			if isProtoMessageKind(valueKind) || isProtoInt64Kind(valueKind) {
				msg.Get(fd).Map().Range(func(mk protoreflect.MapKey, mv protoreflect.Value) bool {
					item, exists := mp[mk.String()]
					if !exists {
						return true
					}
					if isProtoMessageKind(valueKind) {
						normalizeProtoJSON(mv.Message(), item)
					} else if s, ok := item.(string); ok {
						mp[mk.String()] = json.Number(s)
					}
					return true
				})
			}
		default:
			if isProtoMessageKind(fd.Kind()) {
				normalizeProtoJSON(msg.Get(fd).Message(), raw)
			} else if isProtoInt64Kind(fd.Kind()) {
				if s, ok := raw.(string); ok {
					obj[key] = json.Number(s)
				}
			}
		}
	}
}

// isProtoMessageKind 判断字段是否为嵌套消息类型。
func isProtoMessageKind(kind protoreflect.Kind) bool {
	return kind == protoreflect.MessageKind || kind == protoreflect.GroupKind
}

// isProtoInt64Kind 判断字段是否属于会被 protojson 编码为字符串的 64 位整数类型。
func isProtoInt64Kind(kind protoreflect.Kind) bool {
	switch kind {
	case protoreflect.Int64Kind, protoreflect.Uint64Kind, protoreflect.Sint64Kind,
		protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return true
	default:
		return false
	}
}

// okSocial 在社交下游调用成功后输出统一 JSON；失败时复用网关 gRPC 错误映射。
func okSocial(c *gin.Context, msg proto.Message, err error) {
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, protoToMap(msg))
}

// socialUnavailable 在未装配 social 客户端时快速失败，避免空指针并返回统一服务不可用。
func (h *Handlers) socialUnavailable(c *gin.Context) bool {
	if h.Social != nil {
		return false
	}
	httpx.Fail(c, errcode.Internal, "service unavailable")
	return true
}

// ===== 好友与体力互赠 =====

type sendFriendRequestReq struct {
	TargetPlayerID int64  `json:"target_player_id" binding:"required"`
	Message        string `json:"message"`
}

// SendFriendRequest 发送好友申请。
func (h *Handlers) SendFriendRequest(c *gin.Context) {
	var req sendFriendRequestReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.SendFriendRequest(c.Request.Context(), &socialv1.SendFriendRequestRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID, Message: req.Message,
	})
	okSocial(c, resp, err)
}

// ListFriendRequests 列出收到/发出/全部好友申请。
func (h *Handlers) ListFriendRequests(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListFriendRequests(c.Request.Context(), &socialv1.ListFriendRequestsRequest{
		PlayerId: httpx.PlayerID(c), Direction: c.Query("direction"), Limit: limit,
	})
	okSocial(c, resp, err)
}

type respondFriendRequestReq struct {
	Accept bool `json:"accept"`
}

// RespondFriendRequest 同意或拒绝好友申请。
func (h *Handlers) RespondFriendRequest(c *gin.Context) {
	requestID, ok := parseID(c, "request_id")
	if !ok {
		return
	}
	var req respondFriendRequestReq
	if err := bindOptionalJSON(c, &req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.RespondFriendRequest(c.Request.Context(), &socialv1.RespondFriendRequestRequest{
		PlayerId: httpx.PlayerID(c), RequestId: requestID, Accept: req.Accept,
	})
	okSocial(c, resp, err)
}

// ListFriends 返回好友列表。
func (h *Handlers) ListFriends(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListFriends(c.Request.Context(), &socialv1.ListFriendsRequest{
		PlayerId: httpx.PlayerID(c), Limit: limit,
	})
	okSocial(c, resp, err)
}

// DeleteFriend 删除好友。
func (h *Handlers) DeleteFriend(c *gin.Context) {
	friendID, ok := parseID(c, "friend_id")
	if !ok {
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.DeleteFriend(c.Request.Context(), &socialv1.DeleteFriendRequest{
		PlayerId: httpx.PlayerID(c), FriendId: friendID,
	})
	okSocial(c, resp, err)
}

type blockPlayerReq struct {
	TargetPlayerID int64  `json:"target_player_id" binding:"required"`
	Reason         string `json:"reason"`
}

// BlockPlayer 拉黑玩家。
func (h *Handlers) BlockPlayer(c *gin.Context) {
	var req blockPlayerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.BlockPlayer(c.Request.Context(), &socialv1.BlockPlayerRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID, Reason: req.Reason,
	})
	okSocial(c, resp, err)
}

type unblockPlayerReq struct {
	TargetPlayerID int64 `json:"target_player_id" binding:"required"`
}

// UnblockPlayer 解除拉黑。
func (h *Handlers) UnblockPlayer(c *gin.Context) {
	var req unblockPlayerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.UnblockPlayer(c.Request.Context(), &socialv1.UnblockPlayerRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID,
	})
	okSocial(c, resp, err)
}

// ListBlacklist 返回黑名单列表。
func (h *Handlers) ListBlacklist(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListBlacklist(c.Request.Context(), &socialv1.ListBlacklistRequest{
		PlayerId: httpx.PlayerID(c), Limit: limit,
	})
	okSocial(c, resp, err)
}

type sendStaminaGiftReq struct {
	FriendID int64 `json:"friend_id" binding:"required"`
}

// SendStaminaGift 向好友赠送体力。
func (h *Handlers) SendStaminaGift(c *gin.Context) {
	var req sendStaminaGiftReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.SendStaminaGift(c.Request.Context(), &socialv1.SendStaminaGiftRequest{
		PlayerId: httpx.PlayerID(c), FriendId: req.FriendID,
	})
	okSocial(c, resp, err)
}

// ListStaminaGifts 列出收到或送出的体力赠礼。
func (h *Handlers) ListStaminaGifts(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	received := c.Query("received") == "true" || c.Query("received") == "1"
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListStaminaGifts(c.Request.Context(), &socialv1.ListStaminaGiftsRequest{
		PlayerId: httpx.PlayerID(c), Received: received, Limit: limit,
	})
	okSocial(c, resp, err)
}

// ClaimStaminaGifts 领取体力赠礼（wallet 幂等入账 stamina 币种）。
func (h *Handlers) ClaimStaminaGifts(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ClaimStaminaGifts(c.Request.Context(), &socialv1.ClaimStaminaGiftsRequest{
		PlayerId: httpx.PlayerID(c),
	})
	okSocial(c, resp, err)
}

// ===== 公会 =====

type createGuildReq struct {
	Name     string `json:"name" binding:"required"`
	Notice   string `json:"notice"`
	JoinType string `json:"join_type"`
}

// CreateGuild 创建公会。
func (h *Handlers) CreateGuild(c *gin.Context) {
	var req createGuildReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.CreateGuild(c.Request.Context(), &socialv1.CreateGuildRequest{
		PlayerId: httpx.PlayerID(c), Name: req.Name, Notice: req.Notice, JoinType: req.JoinType,
	})
	okSocial(c, resp, err)
}

// GetMyGuild 查询我的公会详情。
func (h *Handlers) GetMyGuild(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.GetMyGuild(c.Request.Context(), &socialv1.GetMyGuildRequest{
		PlayerId: httpx.PlayerID(c),
	})
	okSocial(c, resp, err)
}

// ListGuilds 查询公会列表。
func (h *Handlers) ListGuilds(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	offset, err := parseOptionalInt32(c.Query("offset"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid offset")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListGuilds(c.Request.Context(), &socialv1.ListGuildsRequest{
		Keyword: c.Query("keyword"), Limit: limit, Offset: offset,
	})
	okSocial(c, resp, err)
}

type applyGuildReq struct {
	Message string `json:"message"`
}

// ApplyGuild 申请加入公会。
func (h *Handlers) ApplyGuild(c *gin.Context) {
	guildID, ok := parseID(c, "guild_id")
	if !ok {
		return
	}
	var req applyGuildReq
	if err := bindOptionalJSON(c, &req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ApplyGuild(c.Request.Context(), &socialv1.ApplyGuildRequest{
		PlayerId: httpx.PlayerID(c), GuildId: guildID, Message: req.Message,
	})
	okSocial(c, resp, err)
}

// ListGuildApplications 查看公会待审批入会申请。
func (h *Handlers) ListGuildApplications(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListGuildApplications(c.Request.Context(), &socialv1.ListGuildApplicationsRequest{
		PlayerId: httpx.PlayerID(c), Limit: limit,
	})
	okSocial(c, resp, err)
}

type respondGuildApplicationReq struct {
	Accept bool `json:"accept"`
}

// RespondGuildApplication 审批入会申请。
func (h *Handlers) RespondGuildApplication(c *gin.Context) {
	appID, ok := parseID(c, "application_id")
	if !ok {
		return
	}
	var req respondGuildApplicationReq
	if err := bindOptionalJSON(c, &req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.RespondGuildApplication(c.Request.Context(), &socialv1.RespondGuildApplicationRequest{
		PlayerId: httpx.PlayerID(c), ApplicationId: appID, Accept: req.Accept,
	})
	okSocial(c, resp, err)
}

// LeaveGuild 退出公会。
func (h *Handlers) LeaveGuild(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.LeaveGuild(c.Request.Context(), &socialv1.LeaveGuildRequest{PlayerId: httpx.PlayerID(c)})
	okSocial(c, resp, err)
}

type targetPlayerReq struct {
	TargetPlayerID int64 `json:"target_player_id" binding:"required"`
}

// KickGuildMember 踢出公会成员。
func (h *Handlers) KickGuildMember(c *gin.Context) {
	var req targetPlayerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.KickGuildMember(c.Request.Context(), &socialv1.KickGuildMemberRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID,
	})
	okSocial(c, resp, err)
}

type setGuildMemberRoleReq struct {
	TargetPlayerID int64  `json:"target_player_id" binding:"required"`
	Role           string `json:"role" binding:"required"`
}

// SetGuildMemberRole 设置成员角色（officer/member）。
func (h *Handlers) SetGuildMemberRole(c *gin.Context) {
	var req setGuildMemberRoleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.SetGuildMemberRole(c.Request.Context(), &socialv1.SetGuildMemberRoleRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID, Role: req.Role,
	})
	okSocial(c, resp, err)
}

// TransferGuildLeader 转让会长。
func (h *Handlers) TransferGuildLeader(c *gin.Context) {
	var req targetPlayerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.TransferGuildLeader(c.Request.Context(), &socialv1.TransferGuildLeaderRequest{
		PlayerId: httpx.PlayerID(c), TargetPlayerId: req.TargetPlayerID,
	})
	okSocial(c, resp, err)
}

type updateGuildReq struct {
	Notice   string `json:"notice"`
	JoinType string `json:"join_type"`
}

// UpdateGuild 修改公会公告与加入方式。
func (h *Handlers) UpdateGuild(c *gin.Context) {
	var req updateGuildReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.UpdateGuild(c.Request.Context(), &socialv1.UpdateGuildRequest{
		PlayerId: httpx.PlayerID(c), Notice: req.Notice, JoinType: req.JoinType,
	})
	okSocial(c, resp, err)
}

// DisbandGuild 解散公会。
func (h *Handlers) DisbandGuild(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.DisbandGuild(c.Request.Context(), &socialv1.DisbandGuildRequest{PlayerId: httpx.PlayerID(c)})
	okSocial(c, resp, err)
}

// DonateGuild 每日金币捐献（wallet 幂等扣款）。
func (h *Handlers) DonateGuild(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.DonateGuild(c.Request.Context(), &socialv1.DonateGuildRequest{PlayerId: httpx.PlayerID(c)})
	okSocial(c, resp, err)
}

// ===== 聊天短轮询 =====

type sendChatMessageReq struct {
	Channel string `json:"channel"`
	GuildID int64  `json:"guild_id"`
	Content string `json:"content" binding:"required"`
}

// SendChatMessage 发送世界/公会聊天消息。
func (h *Handlers) SendChatMessage(c *gin.Context) {
	var req sendChatMessageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.SendChatMessage(c.Request.Context(), &socialv1.SendChatMessageRequest{
		PlayerId: httpx.PlayerID(c), Channel: req.Channel, GuildId: req.GuildID, Content: req.Content,
	})
	okSocial(c, resp, err)
}

// ListChatMessages 短轮询拉取频道增量消息。
func (h *Handlers) ListChatMessages(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	sinceID, err := parseOptionalInt64(c.Query("since_id"))
	if err != nil || sinceID < 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid since_id")
		return
	}
	guildID, err := parseOptionalInt64(c.Query("guild_id"))
	if err != nil || guildID < 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid guild_id")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListChatMessages(c.Request.Context(), &socialv1.ListChatMessagesRequest{
		PlayerId: httpx.PlayerID(c), Channel: c.Query("channel"), GuildId: guildID,
		SinceId: sinceID, Limit: limit,
	})
	okSocial(c, resp, err)
}

type reportChatMessageReq struct {
	Reason string `json:"reason" binding:"required"`
}

// ReportChatMessage 举报聊天消息。
func (h *Handlers) ReportChatMessage(c *gin.Context) {
	messageID, ok := parseID(c, "message_id")
	if !ok {
		return
	}
	var req reportChatMessageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ReportChatMessage(c.Request.Context(), &socialv1.ReportChatMessageRequest{
		PlayerId: httpx.PlayerID(c), MessageId: messageID, Reason: req.Reason,
	})
	okSocial(c, resp, err)
}

// ===== Boss =====

// ListBosses 列出玩家可见 Boss。
func (h *Handlers) ListBosses(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListBosses(c.Request.Context(), &socialv1.ListBossesRequest{
		PlayerId: httpx.PlayerID(c), Limit: limit,
	})
	okSocial(c, resp, err)
}

// GetBoss 查询 Boss 详情。
func (h *Handlers) GetBoss(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.GetBoss(c.Request.Context(), &socialv1.GetBossRequest{
		PlayerId: httpx.PlayerID(c), BossId: c.Param("boss_id"),
	})
	okSocial(c, resp, err)
}

// ListBossRank 查询 Boss 伤害排行。
func (h *Handlers) ListBossRank(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.ListBossRank(c.Request.Context(), &socialv1.ListBossRankRequest{
		BossId: c.Param("boss_id"), Limit: limit,
	})
	okSocial(c, resp, err)
}

// StartBossChallenge 开始 Boss 挑战，返回 battle 开局信息与 boss/challenge 标识。
func (h *Handlers) StartBossChallenge(c *gin.Context) {
	if h.socialUnavailable(c) {
		return
	}
	resp, err := h.Social.StartBossChallenge(c.Request.Context(), &socialv1.StartBossChallengeRequest{
		PlayerId: httpx.PlayerID(c), BossId: c.Param("boss_id"),
	})
	okSocial(c, resp, err)
}

// ===== 管理端社交治理 =====

// socialOperator 从管理员认证上下文提取 operator_id/operator/request_id，供 social 服务二次鉴权与审计。
func socialOperator(c *gin.Context) (int64, string, string) {
	meta := adminAuditMeta(c)
	return meta.GetOperatorId(), meta.GetOperator(), meta.GetRequestId()
}

// AdminCreateBoss 管理端创建 Boss 实例。
func (h *Handlers) AdminCreateBoss(c *gin.Context) {
	var req socialv1.AdminCreateBossRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, requestID := socialOperator(c)
	req.OperatorId, req.Operator, req.RequestId = operatorID, operator, requestID
	resp, err := h.Social.AdminCreateBoss(c.Request.Context(), &req)
	okSocial(c, resp, err)
}

// AdminListBosses 管理端查看 Boss 列表。
func (h *Handlers) AdminListBosses(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, _ := socialOperator(c)
	resp, err := h.Social.AdminListBosses(c.Request.Context(), &socialv1.AdminListBossesRequest{
		Status: c.Query("status"), Limit: limit, OperatorId: operatorID, Operator: operator,
	})
	okSocial(c, resp, err)
}

type adminSettleBossReq struct {
	Reason    string `json:"reason"`
	RequestID string `json:"request_id"`
}

// AdminSettleBoss 管理端手动结算 Boss。
func (h *Handlers) AdminSettleBoss(c *gin.Context) {
	var req adminSettleBossReq
	if err := bindOptionalJSON(c, &req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, requestID := socialOperator(c)
	if req.RequestID != "" {
		requestID = req.RequestID
	}
	resp, err := h.Social.AdminSettleBoss(c.Request.Context(), &socialv1.AdminSettleBossRequest{
		BossId: c.Param("boss_id"), OperatorId: operatorID, Operator: operator,
		Reason: req.Reason, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

type adminSystemMessageReq struct {
	Content   string `json:"content" binding:"required"`
	Reason    string `json:"reason"`
	RequestID string `json:"request_id"`
}

// AdminSendSystemMessage 管理端发送系统消息。
func (h *Handlers) AdminSendSystemMessage(c *gin.Context) {
	var req adminSystemMessageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, requestID := socialOperator(c)
	if req.RequestID != "" {
		requestID = req.RequestID
	}
	resp, err := h.Social.AdminSendSystemMessage(c.Request.Context(), &socialv1.AdminSendSystemMessageRequest{
		Content: req.Content, OperatorId: operatorID, Operator: operator,
		Reason: req.Reason, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

type adminDeleteChatMessageReq struct {
	Reason    string `json:"reason" binding:"required"`
	RequestID string `json:"request_id"`
}

// AdminDeleteChatMessage 管理端删除聊天消息。
func (h *Handlers) AdminDeleteChatMessage(c *gin.Context) {
	messageID, ok := parseID(c, "message_id")
	if !ok {
		return
	}
	var req adminDeleteChatMessageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, requestID := socialOperator(c)
	if req.RequestID != "" {
		requestID = req.RequestID
	}
	resp, err := h.Social.AdminDeleteChatMessage(c.Request.Context(), &socialv1.AdminDeleteChatMessageRequest{
		MessageId: messageID, Reason: req.Reason, OperatorId: operatorID, Operator: operator, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

// AdminListChatReports 管理端查看聊天举报列表。
func (h *Handlers) AdminListChatReports(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, _ := socialOperator(c)
	resp, err := h.Social.AdminListChatReports(c.Request.Context(), &socialv1.AdminListChatReportsRequest{
		Status: c.Query("status"), Limit: limit, OperatorId: operatorID, Operator: operator,
	})
	okSocial(c, resp, err)
}

type adminResolveChatReportReq struct {
	Action    string `json:"action" binding:"required"`
	Remark    string `json:"remark"`
	RequestID string `json:"request_id"`
}

// AdminResolveChatReport 管理端处理聊天举报（delete/dismiss）。
func (h *Handlers) AdminResolveChatReport(c *gin.Context) {
	reportID, ok := parseID(c, "report_id")
	if !ok {
		return
	}
	var req adminResolveChatReportReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.socialUnavailable(c) {
		return
	}
	operatorID, operator, requestID := socialOperator(c)
	if req.RequestID != "" {
		requestID = req.RequestID
	}
	resp, err := h.Social.AdminResolveChatReport(c.Request.Context(), &socialv1.AdminResolveChatReportRequest{
		ReportId: reportID, Action: req.Action, Remark: req.Remark,
		OperatorId: operatorID, Operator: operator, RequestId: requestID,
	})
	okSocial(c, resp, err)
}
