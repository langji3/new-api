package router

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMCPScenarios(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.Log{}, &model.SubscriptionPlan{}, &model.UserSubscription{}))
	var version string
	versionQuery := "SELECT VERSION()"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		versionQuery = "SELECT sqlite_version()"
	}
	require.NoError(t, model.DB.Raw(versionQuery).Scan(&version).Error)
	t.Logf("Database %s %s", common.MainDatabaseType(), version)
	config := operation_setting.GetPaymentSetting()
	before := *config
	t.Cleanup(func() { *config = before })
	config.ComplianceConfirmed = true
	config.ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion
	t.Setenv("MCP_SUBSCRIPTION_WRITES_ENABLED", "false")
	engine := gin.New()
	SetApiRouter(engine)

	createUser := func(name string, role, quota int) int {
		u := model.User{Username: name, AffCode: name, Role: role, Status: common.UserStatusEnabled, Group: "default", Quota: quota}
		require.NoError(t, model.DB.Create(&u).Error)
		return u.Id
	}
	member := createUser("amy", common.RoleCommonUser, 4321)
	second := createUser("bob", common.RoleCommonUser, 777)
	manager := createUser("eve", common.RoleAdminUser, 0)
	issue := func(uid int, expiry int64, scopes ...string) (string, int) {
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		tok := model.UserAccessToken{Name: "test", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw), ExpiresAt: expiry}
		require.NoError(t, tok.SetScopes(scopes))
		require.NoError(t, model.CreateUserAccessToken(uid, &tok, service.AccessTokenMaxPerUser))
		return "Bearer " + raw, tok.Id
	}
	now := common.GetTimestamp()
	mine, myTokenID := issue(member, 0, "wallet:read", "usage:read", "profile:read")
	other, _ := issue(second, 0, "wallet:read", "usage:read")
	admin, _ := issue(manager, 0, "billing:read", "log:read")
	expired, _ := issue(member, now-1, "wallet:read")
	wrongRole, _ := issue(second, 0, "billing:read", "log:read")
	wrongScope, _ := issue(manager, 0, "profile:write")
	writer, _ := issue(manager, 0, "billing:read", "billing:write")
	secondWriter, _ := issue(manager, 0, "billing:read", "billing:write")
	plan := model.SubscriptionPlan{Title: "Monthly", Enabled: true, PriceAmount: 29.9, TotalAmount: 1000, StripePriceId: "private-provider-id"}
	hidden := model.SubscriptionPlan{Title: "Hidden"}
	require.NoError(t, model.DB.Create(&plan).Error)
	require.NoError(t, model.DB.Create(&hidden).Error)
	require.NoError(t, model.DB.Model(&hidden).Update("enabled", false).Error)
	subs := []model.UserSubscription{
		{UserId: member, PlanId: plan.Id, Status: "active", AmountTotal: 1000, AmountUsed: 300, EndTime: now + 9000, NextResetTime: now + 3600},
		{UserId: member, PlanId: plan.Id, Status: "active", AmountTotal: 1000, AmountUsed: 1000, EndTime: now + 7000},
		{UserId: member, PlanId: plan.Id, Status: "active", AmountTotal: 500, AmountUsed: 500, EndTime: now + 6000, NextResetTime: now - 1},
		{UserId: member, PlanId: plan.Id, Status: "expired", EndTime: now - 400},
		{UserId: second, PlanId: hidden.Id, Status: "active", EndTime: now + 6000},
	}
	require.NoError(t, model.DB.Create(&subs).Error)
	logs := []model.Log{
		{UserId: member, CreatedAt: now - 1, Type: model.LogTypeConsume, ModelName: "alpha", Quota: 40, PromptTokens: 15, Content: "private-content", TokenName: "private-key-name"},
		{UserId: member, CreatedAt: now - 400, Type: model.LogTypeConsume, ModelName: "alpha", Quota: 30},
		{UserId: member, CreatedAt: now - 500, Type: model.LogTypeConsume, ModelName: "beta", Quota: 60},
		{UserId: member, CreatedAt: now - 1, Type: model.LogTypeTopup, Quota: 9999},
		{UserId: second, CreatedAt: now - 400, Type: model.LogTypeConsume, ModelName: "other-model", Quota: 500},
	}
	require.NoError(t, model.DB.Create(&logs).Error)
	abilities := []model.Ability{{Group: "default", ChannelId: 1, Model: "open-model", Enabled: true},
		{Group: "default", ChannelId: 2, Model: "open-model", Enabled: true},
		{Group: "hidden-group", ChannelId: 3, Model: "secret-model", Enabled: true},
		{Group: "default", ChannelId: 4, Model: "offline-model", Enabled: false}}
	require.NoError(t, model.DB.Create(&abilities).Error)

	post := func(auth, method string, params any, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		data, err := common.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		require.NoError(t, err)
		r := httptest.NewRequest("POST", "/api/mcp", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		res := httptest.NewRecorder()
		engine.ServeHTTP(res, r)
		assert.Contains(t, res.Header().Get("Cache-Control"), "no-store")
		for _, secret := range []string{"private-provider-id", "private-content", "private-key-name", model.AccessTokenPrefix} {
			require.NotContains(t, res.Body.String(), secret)
		}
		return res
	}
	call := func(auth, name string, args gin.H) string {
		t.Helper()
		res := post(auth, "tools/call", gin.H{"name": name, "arguments": args}, nil)
		require.Equal(t, 200, res.Code, res.Body.String())
		var reply struct {
			Result struct {
				Structured map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		require.NoError(t, common.Unmarshal(res.Body.Bytes(), &reply))
		require.NotNil(t, reply.Result.Structured, res.Body.String())
		body, err := common.Marshal(reply.Result.Structured)
		require.NoError(t, err)
		return string(body)
	}

	for _, tc := range []struct {
		auth   string
		status int
	}{
		{"", 401}, {mine[7:], 401}, {"Bearer sk-invalid", 401}, {expired, 401}, {wrongRole, 403}, {wrongScope, 403},
	} {
		assert.Equal(t, tc.status, post(tc.auth, "tools/list", gin.H{}, nil).Code)
	}
	assert.Equal(t, 403, post(mine, "tools/list", gin.H{}, map[string]string{"Origin": "https://example.invalid"}).Code)
	for _, method := range []string{"GET", "DELETE"} {
		res := httptest.NewRecorder()
		engine.ServeHTTP(res, httptest.NewRequest(method, "/api/mcp", nil))
		assert.Equal(t, 405, res.Code)
	}
	init := post(mine, "initialize", gin.H{"protocolVersion": "2025-11-25", "capabilities": gin.H{}, "clientInfo": gin.H{"name": "sample", "version": "1.0"}}, nil)
	require.Equal(t, http.StatusOK, init.Code, init.Body.String())
	assert.Empty(t, init.Header().Get("Mcp-Session-Id"))
	assert.Contains(t, init.Body.String(), "serverInfo")
	for _, tc := range []struct {
		auth string
		want []string
	}{
		{mine, []string{"check_my_allowance", "compare_plans", "analyze_my_spending", "discover_models"}},
		{admin, []string{"diagnose_user_subscription", "compare_plans", "review_site_activity", "settle_channel_usage"}},
		{writer, []string{"diagnose_user_subscription", "compare_plans"}},
	} {
		res := post(tc.auth, "tools/list", gin.H{}, nil)
		var reply struct {
			Result struct {
				Tools []struct {
					Name        string
					Annotations struct{ ReadOnlyHint bool }
				}
			}
		}
		require.NoError(t, common.Unmarshal(res.Body.Bytes(), &reply))
		var names []string
		for _, tool := range reply.Result.Tools {
			assert.True(t, tool.Annotations.ReadOnlyHint)
			names = append(names, tool.Name)
		}
		assert.ElementsMatch(t, tc.want, names)
	}
	config.ComplianceConfirmed = false
	assert.NotContains(t, call(mine, "compare_plans", gin.H{}), "Monthly")
	config.ComplianceConfirmed = true
	plans := call(mine, "compare_plans", gin.H{})
	assert.Contains(t, plans, "Monthly")
	assert.NotContains(t, plans, "Hidden")
	assert.Contains(t, call(admin, "compare_plans", gin.H{}), "Hidden")
	allowance := call(mine, "check_my_allowance", gin.H{})
	for _, want := range []string{`"wallet_quota":4321`, `"remaining":700`, `"plan_title":"Monthly"`, "depleted", "reset_due"} {
		assert.Contains(t, allowance, want)
	}
	assert.NotContains(t, allowance, "expired")
	peer := call(other, "check_my_allowance", gin.H{})
	assert.Contains(t, peer, `"wallet_quota":777`)
	assert.Contains(t, peer, `"unlimited":true`)
	assert.NotContains(t, peer, "Monthly")
	diagnosis := call(admin, "diagnose_user_subscription", gin.H{"user_id": member})
	assert.Contains(t, diagnosis, `"overlapping_same_plan":true`)
	assert.Contains(t, diagnosis, "expired")
	assert.NotContains(t, diagnosis, "wallet_quota")
	spend := call(mine, "analyze_my_spending", gin.H{"period": "last_7_days"})
	assert.Contains(t, spend, `"total_quota":130`)
	assert.Contains(t, spend, `"spent_quota":70`)
	assert.NotContains(t, spend, "other-model")
	assert.Contains(t, call(admin, "review_site_activity", gin.H{"period": "last_7_days"}), `"total_quota":630`)
	assert.JSONEq(t, `{"models":["open-model"],"count":1}`, call(mine, "discover_models", gin.H{"query": "MODEL"}))
	assert.Contains(t, call(mine, "analyze_my_spending", gin.H{}), "T00:00:00+08:00")
	edge := time.Date(2025, 2, 1, 0, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*3600)).Unix()
	usage := []model.Log{
		{UserId: member, Username: "amy", ChannelId: 3, CreatedAt: edge, Type: model.LogTypeConsume, Quota: 30, PromptTokens: 12, CompletionTokens: 8, ModelName: "demo"},
		{UserId: second, Username: "bob", ChannelId: 3, CreatedAt: edge + 60, Type: model.LogTypeConsume, Quota: 70, ModelName: "demo"},
		{UserId: member, ChannelId: 4, CreatedAt: edge + 100, Type: model.LogTypeConsume, Quota: 1000, ModelName: "another"},
		{UserId: member, ChannelId: 3, CreatedAt: edge - 1, Type: model.LogTypeConsume, Quota: 200},
		{UserId: member, ChannelId: 3, CreatedAt: edge + 86400, Type: model.LogTypeConsume, Quota: 500},
		{UserId: member, ChannelId: 3, CreatedAt: edge + 1, Type: model.LogTypeTopup, Quota: 400},
	}
	require.NoError(t, model.DB.Create(&usage).Error)
	period := gin.H{"start": "2025-02-01", "end": "2025-02-02"}
	assert.Contains(t, call(mine, "analyze_my_spending", period), `"total_quota":1030`)
	site := call(admin, "review_site_activity", period)
	for _, want := range []string{`"total_quota":1100`, `"previous_quota":200`, `"quota_change_percent":450`, `"channel_id":4`} {
		assert.Contains(t, site, want)
	}
	period["channel_id"] = 3
	period["member_ids"] = []int{member}
	settlement := call(admin, "settle_channel_usage", period)
	for _, want := range []string{`"total_quota":100`, `"member_count":1`, `"percent":30`, `"percent":70`, `"prompt_tokens":12`, `"completion_tokens":8`, "amy"} {
		assert.Contains(t, settlement, want)
	}
	assert.NotContains(t, settlement, "bob")

	for _, test := range []struct {
		auth, name string
		args       gin.H
	}{
		{mine, "diagnose_user_subscription", gin.H{"user_id": second}},
		{mine, "check_my_allowance", gin.H{"user_id": second}},
		{admin, "reset_usage", gin.H{"user_id": member}},
		{admin, "diagnose_user_subscription", gin.H{"user_id": 0}},
		{mine, "analyze_my_spending", gin.H{"start": "2026-01-01"}},
		{mine, "discover_models", gin.H{"group": "hidden-group"}},
		{mine, "settle_channel_usage", period},
		{admin, "settle_channel_usage", gin.H{}},
		{admin, "settle_channel_usage", gin.H{"channel_id": 1, "start": "2024-01-01", "end": "2026-01-02"}},
	} {
		r := post(test.auth, "tools/call", gin.H{"name": test.name, "arguments": test.args}, nil)
		require.Equal(t, 200, r.Code)
		assert.NotContains(t, r.Body.String(), "structuredContent")
		var entry model.AuditLog
		require.NoError(t, model.DB.Where("route = ?", "/api/mcp").Last(&entry).Error)
		assert.False(t, entry.Success, "failed call for %s", test.name)
	}
	t.Setenv("MCP_SUBSCRIPTION_WRITES_ENABLED", "true")
	engine = gin.New()
	SetApiRouter(engine)
	assert.NotContains(t, post(admin, "tools/list", gin.H{}, nil).Body.String(), "confirm_subscription_change")
	assert.Contains(t, post(writer, "tools/list", gin.H{}, nil).Body.String(), "confirm_subscription_change")
	t.Run("a delayed preview cannot undo a newer correction", func(t *testing.T) {
		operator := service.NewBusinessServices(manager, 123, common.RoleAdminUser, []string{"billing:read", "billing:write"}, &service.SubscriptionApprovals{})
		input := service.SubscriptionChangeInput{Action: "reset", UserID: member, SubscriptionID: subs[0].Id}
		type delayedQuery struct{}
		ctx := context.WithValue(t.Context(), delayedQuery{}, true)
		entered, resume := make(chan struct{}, 1), make(chan struct{})
		query := model.DB.Callback().Query()
		const hook = "test:delay_first_preview"
		require.NoError(t, query.Before("gorm:query").Register(hook, func(db *gorm.DB) {
			if db.Statement.Context.Value(delayedQuery{}) != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-resume
			}
		}))
		defer func() { assert.NoError(t, query.Remove(hook)) }()
		finished := make(chan error, 1)
		go func() {
			_, err := operator.PreviewSubscriptionChange(ctx, input)
			finished <- err
		}()
		select {
		case <-entered:
		case err := <-finished:
			t.Fatalf("preview ended before the query: %v", err)
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("preview did not enter the query")
		}
		_, err := operator.PreviewSubscriptionChange(t.Context(), service.SubscriptionChangeInput{Action: "reset"})
		close(resume)
		assert.Error(t, err)
		assert.ErrorIs(t, <-finished, model.ErrSubscriptionChanged)
	})
	testSubscriptionChanges(t, member, second, plan.Id, subs, writer, secondWriter, call, func(auth, name string, args gin.H) {
		t.Helper()
		response := post(auth, "tools/call", gin.H{"name": name, "arguments": args}, nil)
		require.NotContains(t, response.Body.String(), "structuredContent")
		require.Contains(t, response.Body.String(), "isError")
	})
	_, err := model.UpdateUserAccessToken(member, myTokenID, "reduced", []string{"usage:read"})
	require.NoError(t, err)
	reduced := post(mine, "tools/call", gin.H{"name": "check_my_allowance", "arguments": gin.H{}}, nil)
	assert.NotContains(t, reduced.Body.String(), "wallet_quota")
	_, err = model.DeleteUserAccessToken(member, myTokenID)
	require.NoError(t, err)
	assert.Equal(t, 401, post(mine, "tools/list", gin.H{}, nil).Code)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", second).Update("status", common.UserStatusDisabled).Error)
	assert.Equal(t, 401, post(other, "tools/list", gin.H{}, nil).Code)
	var audit []model.AuditLog
	require.NoError(t, model.DB.Find(&audit).Error)
	assert.NotContains(t, fmt.Sprint(audit), mine[7:])
}

func testSubscriptionChanges(t *testing.T, member, second, plan int, subs []model.UserSubscription, writer, other string, call func(string, string, gin.H) string, denied func(string, string, gin.H)) {
	t.Helper()
	const preview = "preview_subscription_change"
	const confirm = "confirm_subscription_change"
	prepare := func(action string, user, id int) gin.H {
		t.Helper()
		raw := call(writer, preview, gin.H{"action": action, "user_id": user, "plan_id": plan, "subscription_id": id})
		var data gin.H
		require.NoError(t, common.UnmarshalJsonStr(raw, &data))
		require.NotEmpty(t, data["confirmation_id"])
		return gin.H{"confirmed": true, "confirmation_id": data["confirmation_id"]}
	}
	denied(writer, preview, gin.H{"action": "reset", "user_id": member, "plan_id": plan})
	denied(writer, preview, gin.H{"action": "reset", "user_id": second, "plan_id": plan, "subscription_id": subs[0].Id})
	denied(writer, preview, gin.H{"action": "bind", "user_id": member, "plan_id": plan})
	denied(writer, preview, gin.H{"action": "cancel", "username": "amy", "plan_title": "Monthly"})
	denied(writer, preview, gin.H{"action": "bind", "username": "nobody", "plan_title": "Monthly"})
	denied(writer, preview, gin.H{"action": "delete", "username": "bob", "plan_title": "Hidden"})
	require.NoError(t, model.DB.Model(&model.User{}).Where("id IN ?", []int{member, second}).Update("display_name", "same").Error)
	denied(writer, preview, gin.H{"action": "bind", "username": "same", "plan_title": "Monthly"})
	mismatch := prepare("reset", member, subs[0].Id)
	mismatch["change"] = gin.H{"subscription_id": subs[1].Id}
	denied(writer, confirm, mismatch)
	stale := prepare("reset", member, subs[0].Id)
	require.NoError(t, model.DB.Model(&subs[0]).Update("amount_used", 350).Error)
	denied(writer, confirm, stale)
	reset := prepare("reset", member, subs[0].Id)
	denied(other, confirm, reset)
	var target model.UserSubscription
	require.NoError(t, model.DB.First(&target, subs[0].Id).Error)
	require.EqualValues(t, 350, target.AmountUsed)
	assert.Contains(t, call(writer, confirm, reset), `"action":"reset"`)
	denied(writer, confirm, reset)
	require.NoError(t, model.DB.First(&target, subs[0].Id).Error)
	assert.Zero(t, target.AmountUsed)
	assert.Equal(t, subs[0].NextResetTime, target.NextResetTime)
	var audit model.AuditLog
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND category = ?", member, model.AuditCategoryOperation).Last(&audit).Error)
	assert.Equal(t, common.RoleAdminUser, audit.ActorRole)
	assert.Equal(t, "subscription.user_quota_reset", audit.Action)
	var untouched model.UserSubscription
	require.NoError(t, model.DB.First(&untouched, subs[1].Id).Error)
	assert.EqualValues(t, 1000, untouched.AmountUsed)
	bind := prepare("bind", second, 0)
	assert.Contains(t, call(writer, confirm, bind), `"action":"bind"`)
	denied(writer, confirm, bind)
	var created model.UserSubscription
	require.NoError(t, model.DB.Where("user_id = ? AND plan_id = ?", second, plan).First(&created).Error)
	assert.Equal(t, "active", created.Status)
	named := func(action, title, newTitle string) gin.H {
		t.Helper()
		raw := call(writer, preview, gin.H{"action": action, "username": "bob", "plan_title": title, "new_plan_title": newTitle})
		var data gin.H
		require.NoError(t, common.UnmarshalJsonStr(raw, &data))
		assert.Contains(t, data["summary"], "bob")
		assert.Contains(t, data["summary"], title)
		return gin.H{"confirmation_id": data["confirmation_id"], "confirmed": true}
	}
	oldEnd := created.EndTime
	cancelled := named("renew", "Monthly", "")
	cancelled["confirmed"] = false
	denied(writer, confirm, cancelled)
	cancelled["confirmed"] = true
	denied(writer, confirm, cancelled)
	require.NoError(t, model.DB.Model(&created).Updates(map[string]any{"amount_used": 44, "next_reset_time": oldEnd - 1}).Error)
	renew := named("renew", "Monthly", "")
	denied(other, confirm, renew)
	assert.Contains(t, call(writer, confirm, renew), "已续期")
	denied(writer, confirm, renew)
	require.NoError(t, model.DB.First(&created, created.Id).Error)
	assert.Equal(t, time.Unix(oldEnd, 0).AddDate(0, 1, 0).Unix(), created.EndTime)
	assert.EqualValues(t, 44, created.AmountUsed)
	assert.EqualValues(t, oldEnd-1, created.NextResetTime)
	replacement := model.SubscriptionPlan{Title: "Plus 月卡", Enabled: true, TotalAmount: 7000, DurationUnit: "day", DurationValue: 30, MaxPurchasePerUser: 1}
	require.NoError(t, model.DB.Create(&replacement).Error)
	past := model.UserSubscription{UserId: second, PlanId: replacement.Id, Status: "expired", EndTime: oldEnd - 4000000}
	require.NoError(t, model.DB.Create(&past).Error)
	denied(writer, confirm, named("switch", "Monthly", "Plus 月卡"))
	require.NoError(t, model.DB.First(&created, created.Id).Error)
	assert.Equal(t, "active", created.Status, "a failed replacement must restore the existing plan")
	require.NoError(t, model.DB.Model(&replacement).Update("max_purchase_per_user", 0).Error)
	// Bob still has a valid subscription to a plan that is no longer sold.
	// A destination alone must not silently replace either of his two plans.
	switchToPlus := gin.H{"action": "switch", "username": "bob", "plan_title": "Plus月卡"}
	denied(writer, preview, switchToPlus)
	assert.Contains(t, call(writer, confirm, named("cancel", "Hidden", "")), "已作废")
	var simplified gin.H
	require.NoError(t, common.UnmarshalJsonStr(call(writer, preview, switchToPlus), &simplified))
	assert.Contains(t, simplified["summary"], "Monthly")
	assert.Contains(t, simplified["summary"], "Plus 月卡")
	swap := gin.H{"confirmation_id": simplified["confirmation_id"], "confirmed": true}
	assert.Contains(t, call(writer, confirm, swap), "已更换")
	denied(writer, confirm, swap)
	require.NoError(t, model.DB.First(&created, created.Id).Error)
	assert.Equal(t, "cancelled", created.Status)
	var current model.UserSubscription
	require.NoError(t, model.DB.Where("user_id = ? AND plan_id = ? AND status = ?", second, replacement.Id, "active").First(&current).Error)
	assert.EqualValues(t, 7000, current.AmountTotal)
	assert.Zero(t, current.AmountUsed)
	denied(writer, preview, gin.H{"action": "cancel", "username": "bob", "plan_title": "Plus"})
	assert.Contains(t, call(writer, confirm, named("cancel", "Plus 月卡", "")), "已作废")
	collision := model.SubscriptionPlan{Title: "Plus月卡", Enabled: true, TotalAmount: 3200}
	require.NoError(t, model.DB.Create(&collision).Error)
	denied(writer, preview, gin.H{"action": "bind", "username": "bob", "plan_title": "Plus 月卡"})
	require.NoError(t, model.DB.First(&current, current.Id).Error)
	assert.Equal(t, "cancelled", current.Status)
	assert.Contains(t, call(writer, confirm, named("bind", "Monthly", "")), "已开通")
	call(writer, confirm, prepare("delete", second, created.Id))
	var count int64
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", created.Id).Count(&count).Error)
	assert.Zero(t, count)
}
