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
		return nil, out, err
	})
}

func newMCPServer(p service.InsightPermissions) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "new-api", Version: common.Version},
		&mcp.ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if p.Wallet || p.Billing {
		description := "Compare available plans by price, duration, quota and reset cycle. Zero total_amount means unlimited."
		if p.Billing {
			description = "Compare all plans including disabled ones by price, duration, quota and reset cycle. Zero total_amount means unlimited."
		}
		addBusinessTool(s, "compare_plans", description, true, service.BusinessServices.ComparePlans)
	}
	if p.Wallet {
		addBusinessTool(s, "check_my_allowance", "How much can I still use? Check my wallet, billing preference, plan balances, resets and expirations. Do not add the wallet and plans. Quota units, Unix seconds.", true, service.BusinessServices.CheckMyAllowance)
	}
	if p.Usage {
		addBusinessTool(s, "analyze_my_spending", "Where did my quota go? My consumption, tokens, top models and recent calls for today or a specified interval. Beijing time, end exclusive.", true, service.BusinessServices.AnalyzeMySpending)
	}
	if p.Models {
		addBusinessTool(s, "discover_models", "Find currently supported models for my authorized groups, by model name or family. Does not check a particular API key or upstream health.", true, service.BusinessServices.DiscoverModels)
	}
	if p.Billing {
		addBusinessTool(s, "diagnose_user_subscription", "Admin only. Investigate a user's active and past subscriptions, usage, reset dates and overlaps. Select the exact subscription ID before a change.", true, service.BusinessServices.DiagnoseUserSubscription)
	}
	if p.Manage {
		addBusinessTool(s, "preview_subscription_change", "管理员办理套餐的第一步。明确要求开通 bind、续期 renew、换套餐 switch、清零 reset、作废 cancel 时直接调用预览。只有明确要求永久删除才用 delete。人名或昵称填 username，套餐名称填 plan_title，换套餐时再填 new_plan_title。给了名称就不需要 ID，不要先查订阅或询问编号。例：给小李的月卡续期 → action=renew, username=小李, plan_title=月卡。只有预览提示不唯一时才需要编号。", true, service.BusinessServices.PreviewSubscriptionChange)
		addBusinessTool(s, "confirm_subscription_change", "Admin only. Apply exactly the preview approved by the operator within two minutes. Never infer approval or retry automatically.", false, service.BusinessServices.ConfirmSubscriptionChange)
	}
	if p.SiteUsage {
		addBusinessTool(s, "settle_channel_usage", "Admin only. Allocate a specified channel's consumption by user and quota share for a Beijing-time interval. Optionally select member IDs. Report only, no transfers.", true, service.BusinessServices.SettleChannelUsage)
		addBusinessTool(s, "review_site_activity", "Admin only. Review site-wide usage, highest-spending models and channels, compare to the preceding equal interval, and check current request and token rates.", true, service.BusinessServices.ReviewSiteActivity)
	}
	return s
}
