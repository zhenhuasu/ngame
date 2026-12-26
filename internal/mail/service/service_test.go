package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/mail/model"
	"ngame/internal/mail/repo"
	"ngame/pkg/config"
	"ngame/pkg/idgen"
)

// fakeWallet 记录 wallet.Credit 调用并按 (biz_type,biz_id,currency) 幂等。
type fakeWallet struct {
	walletv1.WalletClient
	balances map[string]int64
	seen     map[string]bool
	calls    int
}

func (w *fakeWallet) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	w.calls++
	key := req.GetBizType() + "|" + req.GetBizId() + "|" + req.GetCurrency()
	if w.seen[key] {
		return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Duplicate: true}, nil
	}
	w.seen[key] = true
	w.balances[req.GetCurrency()] += req.GetAmount()
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balances[req.GetCurrency()], Currency: req.GetCurrency()}, nil
}

// fakePlayer 记录 AddReward 调用（经验走 reward_ledger）。
type fakePlayer struct {
	playerv1.PlayerClient
	expByBiz map[string]int64
}

func (p *fakePlayer) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	if req.GetExp() > 0 {
		if p.expByBiz[req.GetBizId()] == 0 {
			p.expByBiz[req.GetBizId()] = req.GetExp()
		}
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// fakeInventory 记录 AddItem 并按 biz_id 幂等。
type fakeInventory struct {
	inventoryv1.InventoryClient
	counts map[int32]int64
	seen   map[string]bool
}

func (i *fakeInventory) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	if i.seen[req.GetBizId()] {
		return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
	}
	i.seen[req.GetBizId()] = true
	i.counts[req.GetItemId()] += req.GetCount()
	return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
}

func openTestDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return db
}

func newTestService(t *testing.T) (*Service, *repo.Repository, *fakeWallet, *fakePlayer, *fakeInventory) {
	t.Helper()
	svc, r, w, p, inv, _, _ := newTestServiceWithDBs(t)
	return svc, r, w, p, inv
}

// newTestServiceWithDBs 与 newTestService 相同，但额外返回玩家库与 global 库句柄，
// 供清理任务等需要直接造历史/异常状态的测试使用。
func newTestServiceWithDBs(t *testing.T) (*Service, *repo.Repository, *fakeWallet, *fakePlayer, *fakeInventory, *gorm.DB, *gorm.DB) {
	t.Helper()
	playerDB := openTestDB(t, "player.db")
	globalDB := openTestDB(t, "global.db")
	if err := playerDB.AutoMigrate(&model.Mail{}, &model.PlayerMail{}, &model.GlobalMailClaim{}); err != nil {
		t.Fatalf("migrate player db: %v", err)
	}
	if err := globalDB.AutoMigrate(&model.GlobalMail{}, &model.Announcement{}); err != nil {
		t.Fatalf("migrate global db: %v", err)
	}
	r := repo.NewWithGlobal(playerDB, globalDB)
	w := &fakeWallet{balances: map[string]int64{}, seen: map[string]bool{}}
	p := &fakePlayer{expByBiz: map[string]int64{}}
	inv := &fakeInventory{counts: map[int32]int64{}, seen: map[string]bool{}}
	svc := New(r, idgen.NewSnowflake(7), p, inv, w, nil, nil,
		config.CacheConfig{MailTTLSeconds: 2, LocalTTLSeconds: 1},
		config.MailConfig{}, zap.NewNop())
	return svc, r, w, p, inv, playerDB, globalDB
}

// TestListMailsMergesGlobalByVisibilityAndTime 验证个人与全服邮件合并、Region/时间过滤与倒序。
func TestListMailsMergesGlobalByVisibilityAndTime(t *testing.T) {
	svc, r, _, _, _ := newTestService(t)
	ctx := context.Background()
	now := time.Now()
	if _, err := r.CreateMail(ctx, 42, &model.Mail{
		Title: "personal", Content: "p", CreatedAt: now.Add(-10 * time.Second),
	}); err != nil {
		t.Fatalf("create personal mail: %v", err)
	}
	rows := []*model.GlobalMail{
		{ID: 1001, Title: "all-region", RewardJSON: `{"gold":100,"diamond":5,"exp":20,"items":[{"item_id":1,"count":2}]}`, TargetRegion: "all", Status: model.GlobalMailActive, CreatedAt: now.Add(-1 * time.Second)},
		{ID: 1002, Title: "local-region", RewardJSON: `{"gold":50}`, TargetRegion: "local", Status: model.GlobalMailActive, CreatedAt: now.Add(-2 * time.Second)},
		{ID: 1003, Title: "other-region", RewardJSON: `{"gold":1}`, TargetRegion: "region2", Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 1004, Title: "expired", RewardJSON: `{"gold":1}`, StartAt: now.Add(-2 * time.Hour).Unix(), ExpireAt: now.Add(-time.Hour).Unix(), Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 1005, Title: "future", RewardJSON: `{"gold":1}`, StartAt: now.Add(time.Hour).Unix(), Status: model.GlobalMailActive, CreatedAt: now},
	}
	for _, row := range rows {
		if err := r.CreateGlobalMail(ctx, row); err != nil {
			t.Fatalf("create global mail %d: %v", row.ID, err)
		}
	}
	reply, err := svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 42, Region: "local"})
	if err != nil {
		t.Fatalf("list mails: %v", err)
	}
	if len(reply.GetMails()) != 3 {
		t.Fatalf("got %d mails, want 3: %+v", len(reply.GetMails()), reply.GetMails())
	}
	wantTitles := []string{"all-region", "local-region", "personal"}
	for i, want := range wantTitles {
		if reply.GetMails()[i].GetTitle() != want {
			t.Fatalf("mail[%d]=%s want %s", i, reply.GetMails()[i].GetTitle(), want)
		}
	}
	g := reply.GetMails()[0]
	if !g.GetIsGlobal() || g.GetGold() != 100 || g.GetDiamond() != 5 || g.GetExp() != 20 || len(g.GetItems()) != 1 || g.GetRead() || g.GetClaimed() {
		t.Fatalf("global mail fields unexpected: %+v", g)
	}
	// 其他 Region 玩家不可见 local 邮件。
	other, err := svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 43, Region: "region2"})
	if err != nil {
		t.Fatalf("list mails other region: %v", err)
	}
	if len(other.GetMails()) != 2 {
		t.Fatalf("other region got %d mails, want 2: %+v", len(other.GetMails()), other.GetMails())
	}
	for _, m := range other.GetMails() {
		if m.GetTitle() == "local-region" {
			t.Fatalf("local-region mail leaked to region2")
		}
	}
}

// TestGlobalMailClaimIdempotentAndRewards 验证全服邮件已读、领取幂等与奖励入账幂等键。
func TestGlobalMailClaimIdempotentAndRewards(t *testing.T) {
	svc, r, w, p, inv := newTestService(t)
	ctx := context.Background()
	if err := r.CreateGlobalMail(ctx, &model.GlobalMail{
		ID:           2001,
		Title:        "全服补偿",
		Content:      "补偿内容",
		RewardJSON:   `{"gold":100,"diamond":5,"exp":20,"items":[{"item_id":1,"count":2}]}`,
		TargetRegion: "local",
		Status:       model.GlobalMailActive,
		CreatedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("create global mail: %v", err)
	}
	if _, err := svc.ReadMail(ctx, &mailv1.ReadMailRequest{PlayerId: 42, MailId: 2001, Region: "local"}); err != nil {
		t.Fatalf("read global mail: %v", err)
	}
	list, err := svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 42, Region: "local"})
	if err != nil || len(list.GetMails()) != 1 || !list.GetMails()[0].GetRead() || list.GetMails()[0].GetClaimed() {
		t.Fatalf("after read list unexpected: list=%+v err=%v", list, err)
	}
	claim, err := svc.ClaimMail(ctx, &mailv1.ClaimMailRequest{PlayerId: 42, MailId: 2001, Region: "local"})
	if err != nil {
		t.Fatalf("claim global mail: %v", err)
	}
	if !claim.GetOk() || claim.GetGold() != 100 || claim.GetDiamond() != 5 || claim.GetExp() != 20 || len(claim.GetItems()) != 1 {
		t.Fatalf("claim reply unexpected: %+v", claim)
	}
	if w.balances["gold"] != 100 || w.balances["diamond"] != 5 {
		t.Fatalf("wallet balances unexpected: %+v", w.balances)
	}
	if !w.seen["global_mail_claim|global_mail:2001|gold"] || !w.seen["global_mail_claim|global_mail:2001|diamond"] {
		t.Fatalf("wallet idempotency keys unexpected: %+v", w.seen)
	}
	if p.expByBiz["global_mail:2001:exp"] != 20 {
		t.Fatalf("exp ledger key unexpected: %+v", p.expByBiz)
	}
	if inv.counts[1] != 2 || !inv.seen["global_mail:2001:item:1"] {
		t.Fatalf("inventory grant unexpected: counts=%+v seen=%+v", inv.counts, inv.seen)
	}
	// 重复领取：业务返回已领取，且不重复入账。
	dup, err := svc.ClaimMail(ctx, &mailv1.ClaimMailRequest{PlayerId: 42, MailId: 2001, Region: "local"})
	if err != nil {
		t.Fatalf("duplicate claim err: %v", err)
	}
	if dup.GetOk() || !strings.Contains(dup.GetReason(), "already") {
		t.Fatalf("duplicate claim reply unexpected: %+v", dup)
	}
	if w.balances["gold"] != 100 || inv.counts[1] != 2 {
		t.Fatalf("duplicate claim double credited: wallet=%+v inv=%+v", w.balances, inv.counts)
	}
	list, err = svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 42, Region: "local"})
	if err != nil || !list.GetMails()[0].GetClaimed() {
		t.Fatalf("list after claim should show claimed: %+v err=%v", list, err)
	}
	// 非目标 Region 不能读取/领取，按 NotFound 拒绝。
	if _, err := svc.ClaimMail(ctx, &mailv1.ClaimMailRequest{PlayerId: 42, MailId: 2001, Region: "region2"}); status.Code(err) != codes.NotFound {
		t.Fatalf("wrong region claim code=%v want NotFound", status.Code(err))
	}
}

// TestAnnouncementChannelFilterAndCacheInvalidation 验证公告渠道过滤、有效时间与写后缓存失效。
func TestAnnouncementChannelFilterAndCacheInvalidation(t *testing.T) {
	svc, r, _, _, _ := newTestService(t)
	ctx := context.Background()
	now := time.Now()
	rows := []*model.Announcement{
		{ID: 1, Title: "全渠道", Content: "a", Channel: "all", Pinned: true, Status: model.AnnouncementActive, CreatedAt: now},
		{ID: 2, Title: "iOS", Content: "b", Channel: "ios", Status: model.AnnouncementActive, CreatedAt: now},
		{ID: 3, Title: "过期", Content: "c", Channel: "all", EndAt: now.Add(-time.Hour).Unix(), Status: model.AnnouncementActive, CreatedAt: now},
		{ID: 4, Title: "未来", Content: "d", Channel: "all", StartAt: now.Add(time.Hour).Unix(), Status: model.AnnouncementActive, CreatedAt: now},
	}
	for _, a := range rows {
		if err := r.CreateAnnouncement(ctx, a); err != nil {
			t.Fatalf("create announcement %d: %v", a.ID, err)
		}
	}
	all, err := svc.ListAnnouncements(ctx, &mailv1.ListAnnouncementsRequest{})
	if err != nil || len(all.GetAnnouncements()) != 2 || all.GetAnnouncements()[0].GetTitle() != "全渠道" {
		t.Fatalf("list all announcements unexpected: %+v err=%v", all, err)
	}
	ios, err := svc.ListAnnouncements(ctx, &mailv1.ListAnnouncementsRequest{Channel: "ios"})
	if err != nil || len(ios.GetAnnouncements()) != 2 {
		t.Fatalf("list ios announcements unexpected: %+v err=%v", ios, err)
	}
	android, err := svc.ListAnnouncements(ctx, &mailv1.ListAnnouncementsRequest{Channel: "android"})
	if err != nil || len(android.GetAnnouncements()) != 1 || android.GetAnnouncements()[0].GetTitle() != "全渠道" {
		t.Fatalf("list android announcements unexpected: %+v err=%v", android, err)
	}
	// 创建新公告后缓存应立即失效，列表马上看到新公告。
	if _, err := svc.CreateAnnouncement(ctx, &mailv1.CreateAnnouncementRequest{
		Title: "新公告", Content: "x", Channel: "android", SortOrder: 10,
	}); err != nil {
		t.Fatalf("create announcement: %v", err)
	}
	android, err = svc.ListAnnouncements(ctx, &mailv1.ListAnnouncementsRequest{Channel: "android"})
	if err != nil || len(android.GetAnnouncements()) != 2 {
		t.Fatalf("new announcement not visible after cache invalidation: %+v err=%v", android, err)
	}
}

// TestCreateGlobalMailValidatesAndInvalidatesCache 验证管理端创建校验与全服邮件缓存失效。
func TestCreateGlobalMailValidatesAndInvalidatesCache(t *testing.T) {
	svc, _, _, _, _ := newTestService(t)
	ctx := context.Background()
	// 先读一次建立空列表缓存。
	if reply, err := svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 77, Region: "local"}); err != nil || len(reply.GetMails()) != 0 {
		t.Fatalf("initial list unexpected: %+v err=%v", reply, err)
	}
	if _, err := svc.CreateGlobalMail(ctx, &mailv1.CreateGlobalMailRequest{
		Title: "bad", RewardJson: `{"gold":-1}`,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative reward code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.CreateGlobalMail(ctx, &mailv1.CreateGlobalMailRequest{
		Title: "bad time", StartAt: 200, ExpireAt: 100,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad time code=%v want InvalidArgument", status.Code(err))
	}
	created, err := svc.CreateGlobalMail(ctx, &mailv1.CreateGlobalMailRequest{
		Title: "立即生效", Content: "c", RewardJson: `{"gold":10}`, TargetRegion: "local",
	})
	if err != nil || created.GetId() <= 0 {
		t.Fatalf("create global mail: reply=%+v err=%v", created, err)
	}
	reply, err := svc.ListMails(ctx, &mailv1.ListMailsRequest{PlayerId: 77, Region: "local"})
	if err != nil || len(reply.GetMails()) != 1 || reply.GetMails()[0].GetId() != created.GetId() {
		t.Fatalf("created global mail not visible immediately: %+v err=%v", reply, err)
	}
}

// TestCleanupExpiredGlobalClaims 验证只删除已过期全服邮件的领取状态：
// 未过期、永不过期以及过期但仍在保留窗口内的邮件 claim 必须保留。
func TestCleanupExpiredGlobalClaims(t *testing.T) {
	svc, r, _, _, _, playerDB, _ := newTestServiceWithDBs(t)
	ctx := context.Background()
	now := time.Now()
	mails := []*model.GlobalMail{
		{ID: 3001, Title: "expired", ExpireAt: 1000, Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 3002, Title: "expired-in-retention", ExpireAt: 1900, Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 3003, Title: "active", ExpireAt: 5000, Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 3004, Title: "never-expire", ExpireAt: 0, Status: model.GlobalMailActive, CreatedAt: now},
	}
	for _, m := range mails {
		if err := r.CreateGlobalMail(ctx, m); err != nil {
			t.Fatalf("create global mail %d: %v", m.ID, err)
		}
	}
	var claims []model.GlobalMailClaim
	for _, m := range mails {
		for _, pid := range []int64{1, 2} {
			claims = append(claims, model.GlobalMailClaim{
				PlayerID: pid, GlobalMailID: m.ID, Read: true,
				Status: model.GlobalClaimCompleted, ClaimedAt: 900,
				UpdatedAt: now, CreatedAt: now,
			})
		}
	}
	if err := playerDB.Create(&claims).Error; err != nil {
		t.Fatalf("seed claims: %v", err)
	}

	deleted, err := svc.CleanupExpiredGlobalClaims(ctx, 1500)
	if err != nil {
		t.Fatalf("cleanup expired claims: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted=%d want 2 (two players of mail 3001)", deleted)
	}
	var count int64
	if err := playerDB.Model(&model.GlobalMailClaim{}).Where("global_mail_id = ?", 3001).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("expired mail claims remain: count=%d err=%v", count, err)
	}
	for _, id := range []int64{3002, 3003, 3004} {
		if err := playerDB.Model(&model.GlobalMailClaim{}).Where("global_mail_id = ?", id).Count(&count).Error; err != nil || count != 2 {
			t.Fatalf("mail %d claims should be kept: count=%d err=%v", id, count, err)
		}
	}

	// 保留窗口外（cutoff=2000）再清理一次：只删除 mail 3002 的领取状态。
	deleted, err = svc.CleanupExpiredGlobalClaims(ctx, 2000)
	if err != nil || deleted != 2 {
		t.Fatalf("second cleanup deleted=%d err=%v want 2", deleted, err)
	}
	for _, id := range []int64{3003, 3004} {
		if err := playerDB.Model(&model.GlobalMailClaim{}).Where("global_mail_id = ?", id).Count(&count).Error; err != nil || count != 2 {
			t.Fatalf("mail %d claims should still be kept: count=%d err=%v", id, count, err)
		}
	}

	// 第三批：过期邮件跨多个清理批次时游标不重复扫描且全部删完。
	var manyClaims []model.GlobalMailClaim
	for i := 0; i < globalClaimCleanupMailBatch+1; i++ {
		id := int64(4000 + i)
		if err := r.CreateGlobalMail(ctx, &model.GlobalMail{
			ID: id, Title: "batch", ExpireAt: 10, Status: model.GlobalMailActive, CreatedAt: now,
		}); err != nil {
			t.Fatalf("create bulk global mail %d: %v", id, err)
		}
		manyClaims = append(manyClaims, model.GlobalMailClaim{
			PlayerID: 9, GlobalMailID: id, Status: model.GlobalClaimCompleted, ClaimedAt: 1, UpdatedAt: now, CreatedAt: now,
		})
	}
	if err := playerDB.Create(&manyClaims).Error; err != nil {
		t.Fatalf("seed bulk claims: %v", err)
	}
	deleted, err = svc.CleanupExpiredGlobalClaims(ctx, 100)
	if err != nil || deleted != int64(len(manyClaims)) {
		t.Fatalf("bulk cleanup deleted=%d err=%v want %d", deleted, err, len(manyClaims))
	}
}

// TestRunExpiredClaimCleanup 验证保留天数为 0 时不启动清理，启用后后台循环立即清理过期领取状态。
func TestRunExpiredClaimCleanup(t *testing.T) {
	svc, r, _, _, _, playerDB, _ := newTestServiceWithDBs(t)
	ctx := context.Background()
	now := time.Now()
	mails := []*model.GlobalMail{
		{ID: 5001, Title: "expired", ExpireAt: now.Add(-48 * time.Hour).Unix(), Status: model.GlobalMailActive, CreatedAt: now},
		{ID: 5002, Title: "active", ExpireAt: now.Add(24 * time.Hour).Unix(), Status: model.GlobalMailActive, CreatedAt: now},
	}
	for _, m := range mails {
		if err := r.CreateGlobalMail(ctx, m); err != nil {
			t.Fatalf("create global mail %d: %v", m.ID, err)
		}
	}
	for _, m := range mails {
		row := model.GlobalMailClaim{PlayerID: 5, GlobalMailID: m.ID, Status: model.GlobalClaimCompleted, ClaimedAt: 1, UpdatedAt: now, CreatedAt: now}
		if err := playerDB.Create(&row).Error; err != nil {
			t.Fatalf("seed claim %d: %v", m.ID, err)
		}
	}

	// 保留天数 0 表示禁用：函数应立即返回且不删除任何记录。
	svc.RunExpiredClaimCleanup(ctx, 0, time.Millisecond, zap.NewNop())
	var count int64
	if err := playerDB.Model(&model.GlobalMailClaim{}).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("disabled cleanup changed claims: count=%d err=%v", count, err)
	}

	// 启用后立即执行一次：超过 1 天保留期的过期邮件 claim 被删除，未过期邮件保留。
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go svc.RunExpiredClaimCleanup(runCtx, 1, time.Hour, zap.NewNop())
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := playerDB.Model(&model.GlobalMailClaim{}).Where("global_mail_id = ?", 5001).Count(&count).Error; err != nil {
			t.Fatalf("count expired claim: %v", err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired claim not cleaned in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := playerDB.Model(&model.GlobalMailClaim{}).Where("global_mail_id = ?", 5002).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("active mail claim should remain: count=%d err=%v", count, err)
	}
}
