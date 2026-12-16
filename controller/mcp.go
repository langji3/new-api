package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type insightContextKey struct{}

// The SDK sets its own cache header just before writing. Retain the
// dashboard's privacy policy for both explicit and implicit status codes.
type mcpResponse struct{ gin.ResponseWriter }

func (w mcpResponse) WriteHeader(code int) {
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	w.ResponseWriter.WriteHeader(code)
}
func (w mcpResponse) Write(b []byte) (int, error) {
	if !w.Written() {
		w.WriteHeader(w.Status())
	}
	return w.ResponseWriter.Write(b)
}

func NewMCPHandler() gin.HandlerFunc {
	var changes *service.SubscriptionApprovals
	if os.Getenv("MCP_SUBSCRIPTION_WRITES_ENABLED") == "true" {
		changes = &service.SubscriptionApprovals{}
	}
	// Only immutable tool registries are shared. No identity, token or conversation
	// is retained. Re-evaluate the allowed registry even for calls after tools/list.
	var handlers sync.Map // service.InsightPermissions -> *mcp.StreamableHTTPHandler
	return func(c *gin.Context) {
		if !c.GetBool("use_access_token") || c.GetInt("access_token_id") <= 0 || c.GetBool("access_token_legacy") {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		caller := service.NewBusinessServices(c.GetInt("id"), c.GetInt("access_token_id"), c.GetInt("role"), c.GetStringSlice("access_token_scopes"), changes)
		permissions := caller.Permissions()
		if permissions == (service.InsightPermissions{}) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		cached, ok := handlers.Load(permissions)
		if !ok {
			server := newMCPServer(permissions)
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
			cached, _ = handlers.LoadOrStore(permissions, handler)
		}
		ctx := context.WithValue(c.Request.Context(), insightContextKey{}, caller)
		req := c.Request.Clone(ctx)
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		cached.(*mcp.StreamableHTTPHandler).ServeHTTP(mcpResponse{c.Writer}, req)
	}
}

func addBusinessTool[In, Out any](s *mcp.Server, name, description string, readOnly bool, run func(service.BusinessServices, context.Context, In) (Out, error)) {
	spec := &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{
		ReadOnlyHint: readOnly, IdempotentHint: readOnly, DestructiveHint: new(!readOnly), OpenWorldHint: new(false),
	}}
	mcp.AddTool(s, spec, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		caller, ok := ctx.Value(insightContextKey{}).(service.BusinessServices)
		if !ok {
			var empty Out
			return nil, empty, errors.New("Missing authenticated caller.")
		}
		out, err := run(caller, ctx, in)
		var refusal *service.PreviewRefusal
		if errors.As(err, &refusal) {
			// Refusals remain MCP failures. Only a known reason code belongs
			// in metadata, never request details or a confirmation.
			result := &mcp.CallToolResult{Meta: mcp.Meta{"langji3.top/preview-reason": refusal.Code}}
			result.SetError(refusal)
			return result, out, nil
		}
		return nil, out, err
	})
}

func newMCPServer(p service.InsightPermissions) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "new-api", Version: common.Version},
		&mcp.ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if p.Wallet || p.Billing {
		description := "比较在售套餐的价格、期限、额度和重置周期。总额度为零表示不限量。"
		if p.Billing {
			description += " 仅公开在售项用 public_only，管理员不指定时含已下架项。"
		}
		addBusinessTool(s, "compare_plans", description, true, service.BusinessServices.ComparePlans)
	}
	if p.Wallet {
		addBusinessTool(s, "check_my_allowance", "How much can I still use? Check my wallet, billing preference, plan balances, resets and expirations. Do not add the wallet and plans. Quota units, Unix seconds.", true, service.BusinessServices.CheckMyAllowance)
	}
	if p.Usage || p.SiteUsage {
		description := "查看本人指定时段用量、请求数、输入输出、主要模型和最近调用。北京时间，结束时间不含在内。"
		if p.SiteUsage {
			description = "按站内账号名查某人指定时段的消耗、请求数和输入输出。最近一个月用 last_month_rolling，上个月用 last_month。公开摘要只用完整账号名，管理分析可选显示名或编号。"
		}
		addBusinessTool(s, "analyze_usage", description, true, service.BusinessServices.AnalyzeUsage)
	}
	if p.Models {
		addBusinessTool(s, "discover_models", "查询可用模型目录，支持按模型名称或系列筛选。目录不代表具体密钥可用或上游健康。", true, service.BusinessServices.DiscoverModels)
	}
	if p.Billing {
		addBusinessTool(s, "diagnose_user_subscription", "按站内账号、显示名或用户 ID 查套餐、用量、重置和到期时间。重名或未找到时只返回 selection，不返回其他人的订阅。", true, service.BusinessServices.DiagnoseUserSubscription)
	}
	if p.Manage {
		addBusinessTool(s, "preview_subscription_change", "按站内账号名或编号预览套餐变更。纯数字账号名也用 username。仅在用尽时重置须传 action=reset 和 only_if_depleted=true，预览和确认时均会复核。对象不明确时返回 selection。成功时返回 presentation 和两分钟内有效的确认凭据，预览不会执行变更。永久删除必须明确指定订阅编号。", true, service.BusinessServices.PreviewSubscriptionChange)
		addBusinessTool(s, "confirm_subscription_change", "Admin only. Apply exactly the preview approved by the operator within two minutes. Never infer approval or retry automatically.", false, service.BusinessServices.ConfirmSubscriptionChange)
	}
	if p.SiteUsage {
		addBusinessTool(s, "settle_channel_usage", "按渠道名称或编号统计北京时间区间的消耗、成员占比和未归入指定成员的余量。名称不唯一时返回 selection。只出报表，不转账。", true, service.BusinessServices.SettleChannelUsage)
		addBusinessTool(s, "review_site_activity", "Admin only. Review site-wide usage, highest-spending models and channels, compare to the preceding equal interval, and check current request and token rates.", true, service.BusinessServices.ReviewSiteActivity)
	}
	return s
}
