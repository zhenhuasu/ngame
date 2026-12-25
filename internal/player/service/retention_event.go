// Package service 消费登录、支付、商店与战斗事件并累计任务/成就进度。
package service

import (
	"context"
	"fmt"
	"math"
	"strings"

	"go.uber.org/zap"

	"ngame/internal/player/repo"
	"ngame/pkg/event"
	"ngame/pkg/metrics"
)

// HandlePaymentSucceeded 消费支付成功事件，累计充值类任务与成就。
func (s *Service) HandlePaymentSucceeded(ctx context.Context, evt event.PaymentSucceeded) error {
	if evt.PlayerID <= 0 {
		return fmt.Errorf("invalid payment succeeded event: player_id required")
	}
	eventID := evt.EventID
	if eventID == "" && evt.OrderID != "" {
		eventID = "payment:" + evt.OrderID
	}
	if eventID == "" {
		return fmt.Errorf("invalid payment succeeded event: event_id or order_id required")
	}
	return s.applyProgressEvent(ctx, event.SubjectPaymentSuccess, evt.PlayerID, eventID, map[string]int32{
		"recharge": 1,
	})
}

// HandleShopPurchased 消费商店购买事件，累计购买次数与金币消费进度。
func (s *Service) HandleShopPurchased(ctx context.Context, evt event.ShopPurchased) error {
	if evt.PlayerID <= 0 {
		return fmt.Errorf("invalid shop purchased event: player_id required")
	}
	eventID := evt.EventID
	if eventID == "" && evt.OrderID != "" {
		eventID = "shop:purchased:" + evt.OrderID
	}
	if eventID == "" {
		return fmt.Errorf("invalid shop purchased event: event_id or order_id required")
	}
	kinds := map[string]int32{"shop_purchase": 1}
	if strings.EqualFold(strings.TrimSpace(evt.Currency), "gold") && evt.Price > 0 {
		delta := evt.Price
		if delta > math.MaxInt32 {
			delta = math.MaxInt32
		}
		kinds["spend_gold"] = int32(delta)
	}
	return s.applyProgressEvent(ctx, event.SubjectShopPurchased, evt.PlayerID, eventID, kinds)
}

// HandlePlayerLogin 消费登录成功事件，累计每日登录任务。
func (s *Service) HandlePlayerLogin(ctx context.Context, evt event.PlayerLogin) error {
	if evt.PlayerID <= 0 {
		return fmt.Errorf("invalid player login event: player_id required")
	}
	eventID := evt.EventID
	if eventID == "" && evt.LoginAt > 0 {
		eventID = fmt.Sprintf("player:login:%d:%d", evt.PlayerID, evt.LoginAt)
	}
	if eventID == "" {
		return fmt.Errorf("invalid player login event: event_id required")
	}
	return s.applyProgressEvent(ctx, event.SubjectPlayerLogin, evt.PlayerID, eventID, map[string]int32{
		"login": 1,
	})
}

// applyBattleSettledProgress 将一次已校验的战斗结算转换为关卡任务/成就进度。
func (s *Service) applyBattleSettledProgress(ctx context.Context, evt event.BattleSettled) error {
	eventID := evt.EventID
	if eventID == "" && evt.BattleID != "" {
		eventID = "battle:settled:" + evt.BattleID
	}
	if eventID == "" {
		return fmt.Errorf("invalid battle settled event: event_id or battle_id required")
	}
	kinds := make(map[string]int32, 3)
	if evt.Won {
		kinds["battle_clear"] = 1
		if evt.Stars > 0 {
			kinds["battle_stars"] = evt.Stars
		}
	}
	if evt.Killed > 0 {
		kinds["battle_kill"] = evt.Killed
	}
	return s.applyProgressEvent(ctx, event.SubjectBattleSettled, evt.PlayerID, eventID, kinds)
}

// applyProgressEvent 按事件类型匹配启用中的任务与成就，生成周期进度增量并在单事务中去重累计。
func (s *Service) applyProgressEvent(ctx context.Context, subject string, playerID int64, eventID string, kinds map[string]int32) error {
	quests, err := s.loadQuests(ctx)
	if err != nil {
		metrics.RetentionEventTotal.WithLabelValues(subject, "failed").Inc()
		return err
	}
	achievements, err := s.loadAchievements(ctx)
	if err != nil {
		metrics.RetentionEventTotal.WithLabelValues(subject, "failed").Inc()
		return err
	}
	now := s.nowTime().In(s.retentionLocation(ctx))
	deltas := make([]repo.ProgressDelta, 0, len(quests)+len(achievements))
	for _, q := range quests {
		if !q.GetEnabled() {
			continue
		}
		delta := kinds[q.GetType()]
		if delta <= 0 {
			continue
		}
		target := q.GetTarget()
		if target <= 0 {
			target = 1
		}
		deltas = append(deltas, repo.ProgressDelta{
			QuestID:   q.GetQuestId(),
			PeriodKey: periodKey(q.GetPeriod(), now),
			Delta:     delta,
			Target:    target,
		})
	}
	for _, a := range achievements {
		if !a.GetEnabled() {
			continue
		}
		delta := kinds[a.GetType()]
		if delta <= 0 {
			continue
		}
		target := a.GetTarget()
		if target <= 0 {
			target = 1
		}
		deltas = append(deltas, repo.ProgressDelta{
			QuestID:   a.GetAchievementId(),
			PeriodKey: "once",
			Delta:     delta,
			Target:    target,
		})
	}
	if len(deltas) == 0 {
		return nil
	}
	duplicate, err := s.repo.ApplyEvent(ctx, playerID, eventID, deltas)
	if err != nil {
		s.logger.Error("apply retention event progress",
			zap.String("subject", subject), zap.String("event_id", eventID),
			zap.Int64("player_id", playerID), zap.Error(err))
		metrics.RetentionEventTotal.WithLabelValues(subject, "failed").Inc()
		return err
	}
	if duplicate {
		metrics.RetentionEventTotal.WithLabelValues(subject, "duplicate").Inc()
	} else {
		metrics.RetentionEventTotal.WithLabelValues(subject, "ok").Inc()
	}
	return nil
}
