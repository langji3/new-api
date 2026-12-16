package router

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

// Non-SQLite runs require a fresh, disposable database dedicated to this test.
func setupMCPTestDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("TEST_MCP_DSN")
	if dsn == "" {
		setupRelayRouterTestDB(t)
		return
	}
	require.True(t, strings.Contains(dsn, "/xiaolan_mcp_test_") && strings.Contains(dsn, "127.0.0.1:"), "use a disposable local MCP test database")
	require.False(t, strings.HasPrefix(dsn, "local"), "the local prefix selects SQLite even in a MySQL DSN")
	t.Setenv("SQL_DSN", dsn)
	t.Setenv("LOG_SQL_DSN", "")
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	prev, prevLog, redis, master := model.DB, model.LOG_DB, common.RedisEnabled, common.IsMasterNode
	common.RedisEnabled, common.IsMasterNode = false, false
	require.NoError(t, model.InitDB())
	db := model.DB
	model.LOG_DB = db
	require.False(t, db.Migrator().HasTable(&model.User{}), "MCP fixture requires an empty database")
	t.Cleanup(func() {
		conn, err := db.DB()
		require.NoError(t, err)
		assert.NoError(t, conn.Close())
		model.DB, model.LOG_DB, common.RedisEnabled, common.IsMasterNode = prev, prevLog, redis, master
		common.SetDatabaseTypes(oldMain, oldLog)
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))
}

func TestMCPScenarios(t *testing.T) {
	setupMCPTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.Log{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.Channel{}))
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
		{mine, []string{"check_my_allowance", "compare_plans", "analyze_usage", "discover_models"}},
		{admin, []string{"diagnose_user_subscription", "compare_plans", "analyze_usage", "review_site_activity", "settle_channel_usage"}},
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
	publicPlans := call(admin, "compare_plans", gin.H{"public_only": true})
	assert.Contains(t, publicPlans, "Monthly")
	assert.NotContains(t, publicPlans, "Hidden")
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
	spend := call(mine, "analyze_usage", gin.H{"period": "last_7_days"})
	assert.Contains(t, spend, `"total_quota":130`)
	assert.Contains(t, spend, `"spent_quota":70`)
	assert.NotContains(t, spend, "other-model")
	assert.Contains(t, call(admin, "review_site_activity", gin.H{"period": "last_7_days"}), `"total_quota":630`)
	assert.JSONEq(t, `{"models":["open-model"],"count":1}`, call(mine, "discover_models", gin.H{"query": "MODEL"}))
	assert.Contains(t, call(mine, "analyze_usage", gin.H{}), "T00:00:00+08:00")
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
	assert.Contains(t, call(mine, "analyze_usage", period), `"total_quota":1030`)
	t.Run("account usage by exact name and bounded public summary", func(t *testing.T) {
		byName := gin.H{"username": "amy", "start": period["start"], "end": period["end"]}
		full := call(admin, "analyze_usage", byName)
		assert.Contains(t, full, `"total_quota":1030`)
		assert.Contains(t, full, `"top_models"`)
		assert.Contains(t, full, `"another"`)
		assert.NotContains(t, full, `"other-model"`)
		byName["public_only"] = true
		summary := call(admin, "analyze_usage", byName)
		for _, value := range []string{`"username":"amy"`, `"total_quota":1030`, `"total_requests":2`, `"prompt_tokens":12`, `"completion_tokens":8`, `"formatted"`} {
			assert.Contains(t, summary, value)
		}
		for _, label := range []string{"user_id", "recent_calls", "top_models", "another", "wallet", "subscription", "channel_id", "token_name", "display_name"} {
			assert.NotContains(t, summary, label)
		}
		assert.Contains(t, call(admin, "analyze_usage", gin.H{"user_id": second, "start": period["start"], "end": period["end"]}), `"total_quota":70`)
		assert.Contains(t, call(admin, "analyze_usage", gin.H{"username": "eve", "period": "last_7_days", "public_only": true}), `"total_requests":0`)
		for _, name := range []string{"amy%", "am_", "nobody"} {
			absent := call(admin, "analyze_usage", gin.H{"username": name, "public_only": true})
			assert.Contains(t, absent, "not_found")
			assert.NotContains(t, absent, "total_quota")
		}
	})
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
	require.NoError(t, model.DB.Create(&[]model.Channel{
		{Id: 3, Name: "北美线路", Key: "private-key-name"},
		{Id: 4, Name: "共享线路", Key: "private-key-name"},
		{Id: 5, Name: "共享线路", Key: "private-key-name"},
	}).Error)
	byName := call(admin, "settle_channel_usage", gin.H{"channel_name": "北美线路", "start": "2025-02-01", "end": "2025-02-02"})
	for _, want := range []string{`"channel_id":3`, `"total_quota":100`, `"percent":30`, `"percent":70`, "amy", "bob"} {
		assert.Contains(t, byName, want)
	}
	for _, q := range []gin.H{{"channel_name": "共享线路"}, {"channel_name": "没有的线路"}, {"channel_name": "北美线路", "channel_id": 4}} {
		body := call(admin, "settle_channel_usage", q)
		assert.Contains(t, body, `"field":"channel_id"`)
		assert.NotContains(t, body, `"total_quota"`)
	}
	previousMonth := call(admin, "settle_channel_usage", gin.H{"channel_name": "北美线路", "period": "last_month"})
	thisMonth := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	first := time.Date(thisMonth.Year(), thisMonth.Month(), 1, 0, 0, 0, 0, thisMonth.Location())
	assert.Contains(t, previousMonth, first.AddDate(0, -1, 0).Format(time.RFC3339))
	assert.Contains(t, previousMonth, first.Format(time.RFC3339))
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", member).Updates(map[string]any{"display_name": "小王", "email": "private-content"}).Error)
	byDisplay := call(admin, "diagnose_user_subscription", gin.H{"username": "小王"})
	assert.Contains(t, byDisplay, `"username":"amy"`)
	assert.Contains(t, byDisplay, `"remaining":700`)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", second).Update("display_name", "小王").Error)
	pick := call(admin, "diagnose_user_subscription", gin.H{"username": "小王"})
	assert.Contains(t, pick, `"label":"amy"`)
	assert.Contains(t, pick, `"label":"bob"`)
	for _, want := range []string{"needs_selection", "amy", "bob", `"field":"user_id"`} {
		assert.Contains(t, pick, want)
	}
	assert.NotContains(t, pick, "Monthly")
	assert.NotContains(t, pick, "remaining")
	assert.Contains(t, call(admin, "diagnose_user_subscription", gin.H{"username": "小王", "user_id": second}), "Hidden")
	assert.Contains(t, call(admin, "diagnose_user_subscription", gin.H{"username": "未注册"}), "not_found")
	assert.Contains(t, call(admin, "diagnose_user_subscription", gin.H{"username": "小王", "user_id": manager}), "not_found")
	assert.Contains(t, call(admin, "analyze_usage", gin.H{"username": "小王"}), "needs_selection")
	publicUnmatched := call(admin, "analyze_usage", gin.H{"username": "小王", "public_only": true})
	assert.Contains(t, publicUnmatched, "not_found")
	assert.NotContains(t, publicUnmatched, "amy")
	assert.NotContains(t, publicUnmatched, "bob")
	missingAccount := call(admin, "analyze_usage", gin.H{"period": "last_month_rolling", "public_only": true})
	assert.Contains(t, missingAccount, "needs_input")
	assert.Contains(t, missingAccount, `"field":"username"`)
	assert.NotContains(t, missingAccount, "total_quota")
	assert.NotContains(t, missingAccount, "recent_calls")

	for _, test := range []struct {
		auth, name string
		args       gin.H
	}{
		{mine, "diagnose_user_subscription", gin.H{"user_id": second}},
		{mine, "diagnose_user_subscription", gin.H{"username": "小王"}},
		{mine, "settle_channel_usage", gin.H{"channel_name": "北美线路"}},
		{mine, "check_my_allowance", gin.H{"user_id": second}},
		{admin, "reset_usage", gin.H{"user_id": member}},
		{admin, "diagnose_user_subscription", gin.H{"user_id": 0}},
		{mine, "analyze_usage", gin.H{"start": "2026-01-01"}},
		{mine, "analyze_usage", gin.H{"username": "bob"}},
		{mine, "analyze_usage", gin.H{"user_id": second}},
		{mine, "analyze_usage", gin.H{"username": "bob", "public_only": true}},
		{admin, "analyze_usage", gin.H{}},
		{admin, "analyze_usage", gin.H{"public_only": true, "username": "amy", "user_id": second}},
		{admin, "analyze_usage", gin.H{"username": "amy", "start": "2025-01-02", "end": "2025-01-01"}},
		{writer, "analyze_usage", gin.H{"username": "amy"}},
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
	assert.Contains(t, post(writer, "tools/list", gin.H{}, nil).Body.String(), "only_if_depleted")
	t.Run("preview failures carry only verified business reasons", func(t *testing.T) {
		const tool = "preview_subscription_change"
		const key = "langji3.top/preview-reason"
		rejected := post(admin, "tools/call", gin.H{"name": tool, "arguments": gin.H{"action": "reset", "username": "eve"}}, nil)
		assert.NotContains(t, rejected.Body.String(), key)
		assert.NotContains(t, rejected.Body.String(), "confirmation_id")
		numeric := createUser("900001123", common.RoleCommonUser, 100)
		require.NoError(t, model.DB.Create(&model.Log{UserId: numeric, CreatedAt: now - 1, Type: model.LogTypeConsume, Quota: 19}).Error)
		usage := call(admin, "analyze_usage", gin.H{"username": "900001123", "public_only": true, "period": "last_month_rolling"})
		assert.Contains(t, usage, `"total_requests":1`)
		missingID := call(writer, tool, gin.H{"action": "reset", "user_id": 900001123})
		assert.Contains(t, missingID, "not_found")
		assert.NotContains(t, missingID, "confirmation_id")
		for _, tc := range []struct {
			args gin.H
			want string
		}{
			{gin.H{"action": "reset", "username": "900001123"}, "no_matching_active_subscription"},
			{gin.H{"action": "reset", "user_id": member, "subscription_id": subs[3].Id}, "no_matching_active_subscription"},
			{gin.H{"action": "bind", "user_id": member, "plan_id": plan.Id}, "plan_already_active"},
			{gin.H{"action": "reset", "subscription_id": subs[0].Id, "user_id": member, "only_if_depleted": true}, "depletion_condition_unmet"},
			{gin.H{"action": "reset", "subscription_id": subs[2].Id, "user_id": member, "only_if_depleted": true}, "depletion_condition_unmet"},
			{gin.H{"action": "reset", "user_id": -1}, ""},
			{gin.H{"action": "delete", "user_id": member, "subscription_id": 999999}, ""},
		} {
			res := post(writer, "tools/call", gin.H{"name": tool, "arguments": tc.args}, nil)
			require.Equal(t, http.StatusOK, res.Code)
			var body struct {
				Result struct {
					IsError bool           `json:"isError"`
					Meta    map[string]any `json:"_meta"`
				} `json:"result"`
			}
			require.NoError(t, common.Unmarshal(res.Body.Bytes(), &body))
			require.True(t, body.Result.IsError)
			if tc.want != "" {
				assert.Equal(t, map[string]any{key: tc.want}, body.Result.Meta)
			} else {
				assert.NotContains(t, body.Result.Meta, key)
			}
			assert.NotContains(t, res.Body.String(), "structuredContent")
			assert.NotContains(t, res.Body.String(), "confirmation_id")
			assert.NotContains(t, res.Body.String(), "900001123")
		}
	})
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
	t.Run("conditional reset is checked again when committing", func(t *testing.T) {
		request := func(sub model.UserSubscription) gin.H {
			return gin.H{"action": "reset", "user_id": sub.UserId, "subscription_id": sub.Id, "only_if_depleted": true}
		}
		for _, i := range []int{0, 2, 3, 4} { // unused balance, due reset, expired, unlimited
			denied(writer, preview, request(subs[i]))
		}
		invalid := request(subs[1])
		invalid["action"] = "cancel"
		denied(writer, preview, invalid)
		sub := model.UserSubscription{UserId: member, PlanId: plan, Status: "active", AmountTotal: 100, AmountUsed: 100,
			EndTime: common.GetTimestamp() + 5000, NextResetTime: common.GetTimestamp() + 3000}
		require.NoError(t, model.DB.Create(&sub).Error)
		propose := func() gin.H {
			raw := call(writer, preview, request(sub))
			assert.Contains(t, raw, `"only_if_depleted":true`)
			var result gin.H
			require.NoError(t, common.UnmarshalJsonStr(raw, &result))
			require.NotContains(t, result, "summary")
			require.Contains(t, raw, `"条件":"当前额度已用尽，执行时若额度已恢复则不重置"`)
			require.NotEmpty(t, result["confirmation_id"])
			return gin.H{"confirmed": true, "confirmation_id": result["confirmation_id"]}
		}
		stale := propose()
		// Another reset and some new usage occurred during the human review.
		require.NoError(t, model.DB.Model(&sub).Update("amount_used", 3).Error)
		denied(writer, confirm, stale)
		denied(writer, preview, request(sub))
		require.NoError(t, model.DB.First(&sub, sub.Id).Error)
		assert.EqualValues(t, 3, sub.AmountUsed)
		require.NoError(t, model.DB.Model(&sub).Update("amount_used", 101).Error)
		denied(writer, confirm, stale)
		current := propose()
		denied(other, confirm, current)
		assert.Contains(t, call(writer, confirm, current), `"action":"reset"`)
		denied(writer, confirm, current)
		denied(writer, preview, request(sub))
		next := sub.NextResetTime
		require.NoError(t, model.DB.First(&sub, sub.Id).Error)
		assert.Zero(t, sub.AmountUsed)
		assert.Equal(t, next, sub.NextResetTime)
	})
	prepare := func(action string, user, id int) gin.H {
		t.Helper()
		raw := call(writer, preview, gin.H{"action": action, "user_id": user, "plan_id": plan, "subscription_id": id})
		var data gin.H
		require.NoError(t, common.UnmarshalJsonStr(raw, &data))
		require.NotEmpty(t, data["confirmation_id"])
		return gin.H{"confirmed": true, "confirmation_id": data["confirmation_id"]}
	}
	selection := func(args gin.H, field, status string) string {
		t.Helper()
		raw := call(writer, preview, args)
		assert.Contains(t, raw, `"field":"`+field+`"`)
		assert.Contains(t, raw, status)
		assert.NotContains(t, raw, "confirmation_id")
		assert.NotContains(t, raw, "expires_at")
		return raw
	}
	t.Run("ask only for the missing field before creating a preview", func(t *testing.T) {
		assert.Contains(t, selection(gin.H{"action": "bind", "username": "bob"}, "plan_title", "needs_input"), "套餐")
		assert.Contains(t, selection(gin.H{"action": "bind", "plan_title": "Monthly"}, "username", "needs_input"), "账号")
		assert.Contains(t, selection(gin.H{"action": "switch", "username": "amy"}, "new_plan_title", "needs_input"), "换")
		first := model.SubscriptionPlan{Title: "进阶套餐", Enabled: true, DurationUnit: "month", DurationValue: 1, PriceAmount: 10}
		secondOption := model.SubscriptionPlan{Title: "进阶套餐", Enabled: true, DurationUnit: "year", DurationValue: 1, PriceAmount: 100}
		require.NoError(t, model.DB.Create(&first).Error)
		unique := call(writer, preview, gin.H{"action": "bind", "username": "bob", "plan_title": "进阶套餐"})
		assert.Contains(t, unique, "confirmation_id")
		assert.NotContains(t, unique, `"summary"`)
		var shown struct {
			Presentation struct {
				Action string            `json:"action"`
				Fields map[string]string `json:"fields"`
			} `json:"presentation"`
		}
		require.NoError(t, common.UnmarshalJsonStr(unique, &shown))
		assert.Equal(t, "bind", shown.Presentation.Action)
		assert.Equal(t, map[string]string{
			"账号": fmt.Sprintf("bob（#%d）", second), "套餐": "「进阶套餐」", "时长": "1 个月", "影响": "不扣余额",
		}, shown.Presentation.Fields)
		require.NoError(t, model.DB.Create(&secondOption).Error)
		conflict := selection(gin.H{"action": "bind", "username": "bob", "plan_title": "进阶套餐"}, "plan_id", "needs_selection")
		assert.Contains(t, conflict, "1 个月")
		assert.Contains(t, conflict, "1 年")
		choice := call(writer, preview, gin.H{"action": "bind", "username": "bob", "plan_id": secondOption.Id})
		assert.Contains(t, choice, "confirmation_id")
		assert.Contains(t, choice, "1 年")
	})
	ambiguous := selection(gin.H{"action": "reset", "user_id": member, "plan_id": plan}, "subscription_id", "needs_selection")
	assert.Contains(t, ambiguous, fmt.Sprintf(`"id":%d`, subs[0].Id))
	assert.Contains(t, ambiguous, fmt.Sprintf(`"id":%d`, subs[1].Id))
	denied(writer, preview, gin.H{"action": "reset", "user_id": second, "plan_id": plan, "subscription_id": subs[0].Id})
	denied(writer, preview, gin.H{"action": "bind", "user_id": member, "plan_id": plan})
	selection(gin.H{"action": "cancel", "username": "amy", "plan_title": "Monthly"}, "subscription_id", "needs_selection")
	selection(gin.H{"action": "bind", "username": "nobody", "plan_title": "Monthly"}, "user_id", "not_found")
	denied(writer, preview, gin.H{"action": "delete", "username": "bob", "plan_title": "Hidden"})
	require.NoError(t, model.DB.Model(&model.User{}).Where("id IN ?", []int{member, second}).Update("display_name", "same").Error)
	obsolete := prepare("reset", member, subs[0].Id)
	selection(gin.H{"action": "bind", "username": "same", "plan_title": "Monthly"}, "user_id", "needs_selection")
	denied(writer, confirm, obsolete)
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
	receipt := call(writer, confirm, bind)
	assert.NotContains(t, receipt, `"summary"`)
	assert.Contains(t, receipt, `"action":"bind"`)
	var done struct {
		Presentation struct {
			Action string            `json:"action"`
			Fields map[string]string `json:"fields"`
		} `json:"presentation"`
	}
	require.NoError(t, common.UnmarshalJsonStr(receipt, &done))
	assert.Equal(t, "bind", done.Presentation.Action)
	assert.Equal(t, fmt.Sprintf("bob（#%d）", second), done.Presentation.Fields["账号"])
	assert.Contains(t, done.Presentation.Fields["套餐"], "Monthly")
	assert.Contains(t, done.Presentation.Fields["到期时间"], "北京时间")
	assert.NotContains(t, done.Presentation.Fields, "影响")
	assert.NotContains(t, receipt, "confirmation_id")
	denied(writer, confirm, bind)
	var created model.UserSubscription
	require.NoError(t, model.DB.Where("user_id = ? AND plan_id = ?", second, plan).First(&created).Error)
	assert.Equal(t, "active", created.Status)
	named := func(action, title, newTitle string) gin.H {
		t.Helper()
		raw := call(writer, preview, gin.H{"action": action, "username": "bob", "plan_title": title, "new_plan_title": newTitle})
		var data gin.H
		require.NoError(t, common.UnmarshalJsonStr(raw, &data))
		require.Contains(t, data, "presentation")
		assert.Contains(t, raw, "bob")
		assert.Contains(t, raw, title)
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
	assert.Contains(t, call(writer, confirm, renew), `"action":"renew"`)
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
	selection(switchToPlus, "subscription_id", "needs_selection")
	assert.Contains(t, call(writer, confirm, named("cancel", "Hidden", "")), `"action":"cancel"`)
	var simplified gin.H
	require.NoError(t, common.UnmarshalJsonStr(call(writer, preview, switchToPlus), &simplified))
	details, err := common.Marshal(simplified["presentation"])
	require.NoError(t, err)
	assert.Contains(t, string(details), "Monthly")
	assert.Contains(t, string(details), "Plus 月卡")
	swap := gin.H{"confirmation_id": simplified["confirmation_id"], "confirmed": true}
	assert.Contains(t, call(writer, confirm, swap), `"action":"switch"`)
	denied(writer, confirm, swap)
	require.NoError(t, model.DB.First(&created, created.Id).Error)
	assert.Equal(t, "cancelled", created.Status)
	var current model.UserSubscription
	require.NoError(t, model.DB.Where("user_id = ? AND plan_id = ? AND status = ?", second, replacement.Id, "active").First(&current).Error)
	assert.EqualValues(t, 7000, current.AmountTotal)
	assert.Zero(t, current.AmountUsed)
	selection(gin.H{"action": "cancel", "username": "bob", "plan_title": "Plus"}, "plan_id", "not_found")
	assert.Contains(t, call(writer, confirm, named("cancel", "Plus 月卡", "")), `"action":"cancel"`)
	collision := model.SubscriptionPlan{Title: "Plus月卡", Enabled: true, TotalAmount: 3200}
	require.NoError(t, model.DB.Create(&collision).Error)
	selection(gin.H{"action": "bind", "username": "bob", "plan_title": "Plus 月卡"}, "plan_id", "needs_selection")
	require.NoError(t, model.DB.First(&current, current.Id).Error)
	assert.Equal(t, "cancelled", current.Status)
	assert.Contains(t, call(writer, confirm, named("bind", "Monthly", "")), `"action":"bind"`)
	call(writer, confirm, prepare("delete", second, created.Id))
	var count int64
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", created.Id).Count(&count).Error)
	assert.Zero(t, count)
}
