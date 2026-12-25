// Package service 实现每日签到、连续签到与周期奖励发放。
package service

import (
	"context"
	"strconv"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/player/model"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// GetSignin 返回玩家今日签到状态与连续签到信息。
func (s *Service) GetSignin(ctx context.Context, req *playerv1.GetSigninRequest) (*playerv1.SigninStatus, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	cfg, err := s.loadSigninConfig(ctx)
	if err != nil {
		return nil, err
	}
	loc := s.retentionLocation(ctx)
	now := s.nowTime().In(loc)
	today := now.Format("20060102")
	yesterday := now.AddDate(0, 0, -1).Format("20060102")
	cycleDays := cfg.GetCycleDays()
	if cycleDays <= 0 {
		cycleDays = 1
	}

	todayRow, err := s.repo.GetSignin(ctx, playerID, today)
	if err != nil {
		return nil, status.Error(codes.Internal, "query signin failed")
	}
	signedToday := todayRow != nil
	streak := int32(0)
	dayIndex := int32(1)
	if signedToday {
		streak = todayRow.Streak
		dayIndex = cycleDayIndex(streak, cycleDays)
	} else {
		yRow, err := s.repo.GetSignin(ctx, playerID, yesterday)
		if err != nil {
			return nil, status.Error(codes.Internal, "query signin failed")
		}
		if yRow != nil {
			streak = yRow.Streak
		}
		dayIndex = cycleDayIndex(streak+1, cycleDays)
	}

	since := now.AddDate(0, 0, -31).Format("20060102")
	rows, err := s.repo.ListRecentSignins(ctx, playerID, since)
	if err != nil {
		return nil, status.Error(codes.Internal, "query signin history failed")
	}
	dates := make([]string, 0, len(rows))
	for _, row := range rows {
		dates = append(dates, row.SignDate)
	}
	return &playerv1.SigninStatus{
		Enabled:          cfg.GetEnabled(),
		Today:            today,
		SignedToday:      signedToday,
		Streak:           streak,
		CycleDays:        cycleDays,
		DayIndex:         dayIndex,
		DailyRewardJson:  cfg.GetDailyRewardsJson(),
		StreakRewardJson: cfg.GetStreakRewardsJson(),
		Timezone:         cfg.GetTimezone(),
		SignedDates:      dates,
	}, nil
}

// Signin 执行每日签到。唯一键先写入占位，重复请求仍会幂等补发未完成奖励，
// 因此“首次发奖中途失败”的玩家重试时可以安全补齐而不会重复入账。
func (s *Service) Signin(ctx context.Context, req *playerv1.SigninRequest) (*playerv1.SigninReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	cfg, err := s.loadSigninConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !cfg.GetEnabled() {
		metrics.SigninTotal.WithLabelValues("rejected").Inc()
		return &playerv1.SigninReply{Ok: false, Reason: "signin disabled"}, nil
	}
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}

	loc := s.retentionLocation(ctx)
	now := s.nowTime().In(loc)
	today := now.Format("20060102")
	yesterday := now.AddDate(0, 0, -1).Format("20060102")
	streak := int32(1)
	if yRow, err := s.repo.GetSignin(ctx, playerID, yesterday); err != nil {
		return nil, status.Error(codes.Internal, "query signin failed")
	} else if yRow != nil {
		streak = yRow.Streak + 1
	}

	duplicate, err := s.repo.InsertSignin(ctx, &model.PlayerSignin{
		PlayerID: playerID, SignDate: today, Streak: streak, CreatedAt: now,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "save signin failed")
	}
	if duplicate {
		existing, err := s.repo.GetSignin(ctx, playerID, today)
		if err != nil {
			return nil, status.Error(codes.Internal, "query signin failed")
		}
		if existing != nil {
			streak = existing.Streak
		}
	}

	cycleDays := cfg.GetCycleDays()
	if cycleDays <= 0 {
		cycleDays = 1
	}
	dayIndex := cycleDayIndex(streak, cycleDays)
	dailyMap, err := reward.ParseMap(cfg.GetDailyRewardsJson())
	if err != nil {
		s.logger.Error("invalid signin daily reward config", zap.Error(err))
		return nil, status.Error(codes.Internal, "invalid signin config")
	}
	streakMap, err := reward.ParseMap(cfg.GetStreakRewardsJson())
	if err != nil {
		s.logger.Error("invalid signin streak reward config", zap.Error(err))
		return nil, status.Error(codes.Internal, "invalid signin config")
	}
	rw := mergeRewards(
		pickReward(dailyMap, strconv.Itoa(int(dayIndex))),
		pickReward(streakMap, strconv.Itoa(int(streak))),
	)
	bizID := "signin:" + today
	if err := s.grantReward(ctx, playerID, "signin_reward", bizID, rw); err != nil {
		s.logger.Error("grant signin reward",
			zap.Int64("player_id", playerID), zap.String("date", today), zap.Error(err))
		metrics.SigninTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant signin reward failed")
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	if duplicate {
		metrics.SigninTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.SigninTotal.WithLabelValues("ok").Inc()
	}
	return &playerv1.SigninReply{
		Ok:        true,
		Date:      today,
		Streak:    streak,
		DayIndex:  dayIndex,
		Duplicate: duplicate,
		Gold:      rw.Gold,
		Diamond:   rw.Diamond,
		Exp:       rw.Exp,
		Items:     toItemRewards(rw.Items),
	}, nil
}
