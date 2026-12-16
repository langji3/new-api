package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// A preview is valid only for one operator, one scoped PAT and the exact
// arguments shown. A later preview supersedes it. Restarting invalidates it.
type SubscriptionApprovals struct {
	mu      sync.Mutex
	pending map[int]subscriptionApproval
}
type subscriptionApproval struct {
	operator    int
	id          string
	target      model.SubscriptionAction
	fingerprint [32]byte
	expires     time.Time
	fields      map[string]string
}
type SubscriptionChangeInput struct {
	Action           string `json:"action" jsonschema:"bind (add), cancel (invalidate, keep history), renew (one more term), switch (replace now), reset, or delete (permanent, only if explicitly requested)"`
	UserID           int    `json:"user_id,omitempty" jsonschema:"Only an explicitly supplied internal user ID. Do not infer from a numeric username."`
	Username         string `json:"username,omitempty" jsonschema:"Exact account or display name. Preserve all digits and leading zeros as a string, even for numeric account names."`
	PlanID           int    `json:"plan_id,omitempty" jsonschema:"Plan to add or change. On switch, a single plan without new_plan_id or new_plan_title means the destination."`
	PlanTitle        string `json:"plan_title,omitempty" jsonschema:"Exact title instead of plan_id. On switch, give either the destination alone or the current title with new_plan_title."`
	SubscriptionID   int    `json:"subscription_id,omitempty" jsonschema:"Only required for ambiguity or permanent deletion"`
	NewPlanID        int    `json:"new_plan_id,omitempty" jsonschema:"Destination plan ID for switch only"`
	NewPlanTitle     string `json:"new_plan_title,omitempty" jsonschema:"Destination plan title instead of new_plan_id"`
	AdvanceResetTime bool   `json:"advance_reset_time,omitempty" jsonschema:"Only for reset, true only if asked to recompute the schedule"`
	OnlyIfDepleted   bool   `json:"only_if_depleted,omitempty" jsonschema:"For conditional reset set true. Requires exhausted finite quota and no scheduled reset due at both preview and confirmation."`
}

// PreviewRefusal is a known business outcome with no approval. Clients may
// use its code without inspecting error text or inferring an account status.
type PreviewRefusal struct {
	Code    string
	message string
}

func (r *PreviewRefusal) Error() string { return r.message }

// Presentation carries only the facts the operator should see. No credential,
// raw model, narration, or suggested response is part of these fields.
type SubscriptionPresentation struct {
	Action string            `json:"action"`
	Fields map[string]string `json:"fields"`
}

type SubscriptionReceipt struct {
	model.SubscriptionChangeResult
	Presentation SubscriptionPresentation `json:"presentation"`
}

type SubscriptionPreview struct {
	Presentation   *SubscriptionPresentation `json:"presentation,omitempty"`
	Selection      *model.TargetSelection    `json:"selection,omitempty"`
	Change         *model.SubscriptionAction `json:"change,omitempty"`
	User           string                    `json:"username,omitempty"`
	Plan           string                    `json:"plan_title,omitempty"`
	Impact         string                    `json:"impact,omitempty"`
	CurrentGroup   string                    `json:"current_group,omitempty"`
	UpgradeGroup   string                    `json:"upgrade_group,omitempty"`
	Quota          *int64                    `json:"total_quota,omitempty"`
	Used           *int64                    `json:"used_quota,omitempty"`
	NextReset      int64                     `json:"next_reset_time,omitempty"`
	EndTime        int64                     `json:"end_time,omitempty"`
	ConfirmationID string                    `json:"confirmation_id,omitempty"`
	ExpiresAt      int64                     `json:"expires_at,omitempty"`
}

type ConfirmSubscriptionInput struct {
	ConfirmationID string `json:"confirmation_id" jsonschema:"Single-use ID for this operator and target. Only after explicit approval."`
	Confirmed      bool   `json:"confirmed" jsonschema:"Must be true only after the administrator reviewed the exact preview and explicitly confirmed it."`
}

// Reserve the token's slot before querying. A reservation has no operator,
// so it cannot be confirmed while its contents are still being resolved.
func (s *SubscriptionApprovals) reserve(tokenID int) (subscriptionApproval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[int]subscriptionApproval)
	}
	now := time.Now()
	for id, p := range s.pending {
		if !now.Before(p.expires) {
			delete(s.pending, id)
		}
	}
	if _, found := s.pending[tokenID]; !found && len(s.pending) >= 512 {
		return subscriptionApproval{}, errInsightQuery
	}
	slot := subscriptionApproval{id: rand.Text(), expires: now.Add(2 * time.Minute)}
	s.pending[tokenID] = slot
	return slot, nil
}

func (a SubscriptionManagementService) PreviewSubscriptionChange(ctx context.Context, input SubscriptionChangeInput) (SubscriptionPreview, error) {
	if !a.grants.Manage {
		return SubscriptionPreview{}, errInsightDenied
	}
	approval, err := a.changes.reserve(a.tokenID)
	if err != nil {
		return SubscriptionPreview{}, err
	}
	preview, err := prepareSubscriptionChange(ctx, input, &approval)
	a.changes.mu.Lock()
	defer a.changes.mu.Unlock()
	if a.changes.pending[a.tokenID].id != approval.id {
		return SubscriptionPreview{}, model.ErrSubscriptionChanged
	}
	if err != nil {
		delete(a.changes.pending, a.tokenID)
		var selection *model.TargetSelection
		if errors.As(err, &selection) {
			return SubscriptionPreview{Selection: selection}, nil
		}
		return SubscriptionPreview{}, err
	}
	approval.operator = a.userID
	approval.expires = time.Now().Add(2 * time.Minute)
	a.changes.pending[a.tokenID] = approval
	preview.ConfirmationID, preview.ExpiresAt = approval.id, approval.expires.Unix()
	return preview, nil
}

func prepareSubscriptionChange(ctx context.Context, input SubscriptionChangeInput, approval *subscriptionApproval) (SubscriptionPreview, error) {
	var preview SubscriptionPreview
	// "Switch to X" names only the destination. ResolveSubscriptionAction
	// still requires exactly one active source matching the user and optional subscription ID.
	if input.Action == "switch" && input.NewPlanID == 0 && strings.TrimSpace(input.NewPlanTitle) == "" {
		input.NewPlanID, input.NewPlanTitle = input.PlanID, input.PlanTitle
		input.PlanID, input.PlanTitle = 0, ""
	}
	in := model.SubscriptionAction{
		Action: input.Action, UserID: input.UserID, PlanID: input.PlanID, NewPlanID: input.NewPlanID, SubscriptionID: input.SubscriptionID,
		AdvanceResetTime: input.AdvanceResetTime, OnlyIfDepleted: input.OnlyIfDepleted,
	}
	username, title, newTitle := strings.TrimSpace(input.Username), strings.TrimSpace(input.PlanTitle), strings.TrimSpace(input.NewPlanTitle)
	if min(in.UserID, in.PlanID, in.SubscriptionID, in.NewPlanID) < 0 || int64(max(in.UserID, in.PlanID, in.SubscriptionID, in.NewPlanID)) > 9007199254740991 ||
		max(len(username), len(title), len(newTitle)) > 512 || (in.Action == "bind" && in.SubscriptionID != 0) || (in.Action == "delete" && in.SubscriptionID == 0) ||
		(in.Action != "switch" && (in.NewPlanID > 0 || newTitle != "")) || in.Action != "reset" && (in.AdvanceResetTime || in.OnlyIfDepleted) {
		return preview, errInsightInput
	}
	switch in.Action {
	case "bind":
		preview.Impact = "不扣余额"
	case "renew":
		preview.Impact = "从原到期日延长一个周期，保留已用额度"
	case "switch":
		preview.Impact = "立即生效，新套餐重新计时、计量，不补扣或退款"
	case "reset":
		preview.Impact = "保留原重置时间"
		if in.AdvanceResetTime {
			preview.Impact = "从现在重新计算重置时间"
		}
	case "cancel":
		preview.Impact = "立即生效，保留历史"
	case "delete":
		preview.Impact = "无法恢复"
	default:
		return preview, errInsightInput
	}
	if in.UserID == 0 && username == "" {
		if in.PlanID == 0 && title == "" && newTitle == "" && in.NewPlanID == 0 && in.SubscriptionID == 0 {
			return preview, errInsightInput
		}
		return preview, model.MissingInput("username", "办理对象的站内账号名")
	}
	if in.Action == "bind" && in.PlanID == 0 && title == "" {
		return preview, model.MissingInput("plan_title", "开通的套餐名称")
	}
	if in.Action == "switch" && in.NewPlanID == 0 && newTitle == "" {
		return preview, model.MissingInput("new_plan_title", "要换成的套餐名称")
	}
	in, err := model.ResolveSubscriptionAction(ctx, in, username, title, newTitle)
	if err != nil {
		var selection *model.TargetSelection
		if errors.As(err, &selection) {
			return preview, selection
		}
		switch err {
		case model.ErrSelectUser:
			return preview, errors.New("无法唯一确定账号，请指定用户 ID。")
		case model.ErrSelectPlan:
			return preview, errors.New("无法唯一确定套餐，请指定套餐 ID。")
		case model.ErrSubscriptionTarget:
			// At this stage the account was resolved and the active subscription
			// filter matched no rows. Later validation failures are less specific.
			if in.Action != "delete" {
				return preview, &PreviewRefusal{Code: "no_matching_active_subscription", message: "该账号没有符合本次条件的有效订阅。"}
			}
			return preview, errors.New("该用户没有符合条件的订阅。")
		default:
			return preview, errInsightQuery
		}
	}
	state, err := model.PreviewSubscriptionAction(ctx, in)
	if err != nil {
		if errors.Is(err, model.ErrNotDepleted) {
			return preview, &PreviewRefusal{Code: "depletion_condition_unmet", message: "暂未满足用尽后重置的条件。"}
		}
		if errors.Is(err, model.ErrDuplicateSubscription) {
			return preview, &PreviewRefusal{Code: "plan_already_active", message: "这个账号已有同款有效套餐。如需延长时间，请选择续期。"}
		}
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, model.ErrSubscriptionTarget) {
			return preview, model.ErrSubscriptionTarget
		}
		return preview, errInsightQuery
	}
	hash, err := state.Fingerprint()
	if err != nil {
		return preview, errInsightQuery
	}
	preview.Change = &in
	preview.User, preview.Plan, preview.CurrentGroup = state.Username, state.Plan.Title, state.Group
	who := fmt.Sprintf("%s（#%d）", state.Username, in.UserID)
	if username != "" && username != state.Username {
		who = fmt.Sprintf("%s（%s，#%d）", username, state.Username, in.UserID)
	}
	fields := map[string]string{"账号": who, "套餐": "「" + state.Plan.Title + "」"}
	if term := state.Plan.DurationLabel(); term != "" && (in.Action == "bind" || in.Action == "renew") {
		fields["时长"] = term
	}
	if input.PlanID != 0 {
		fields["套餐"] += fmt.Sprintf("（套餐 #%d）", in.PlanID)
	}
	if in.SubscriptionID != 0 {
		fields["套餐"] += fmt.Sprintf("（订阅 #%d）", in.SubscriptionID)
	}
	if state.NewPlan != nil {
		dest := "「" + state.NewPlan.Title + "」"
		if term := state.NewPlan.DurationLabel(); term != "" {
			fields["时长"] = term
		}
		if input.NewPlanID != 0 {
			dest += fmt.Sprintf("（套餐 #%d）", in.NewPlanID)
		}
		fields["新套餐"] = dest
		preview.UpgradeGroup = state.NewPlan.UpgradeGroup
	}
	if in.Action == "bind" {
		preview.Quota, preview.Used, preview.UpgradeGroup = &state.Plan.TotalAmount, new(int64), state.Plan.UpgradeGroup
	} else {
		preview.Quota, preview.Used = &state.Subscription.AmountTotal, &state.Subscription.AmountUsed
		preview.NextReset, preview.EndTime = state.Subscription.NextResetTime, state.Subscription.EndTime
	}
	if preview.UpgradeGroup != "" && preview.UpgradeGroup != state.Group {
		preview.Impact += "，分组改为 " + preview.UpgradeGroup
	}
	if (in.Action == "cancel" || in.Action == "switch" || in.Action == "delete") && (state.Subscription.UpgradeGroup != "" || state.Subscription.DowngradeGroup != "") {
		preview.Impact += "，原分组权益可能回退"
	}
	// Snapshot the resolved target before adding preview-only qualifications.
	approval.fields, approval.target, approval.fingerprint = maps.Clone(fields), in, hash
	fields["影响"] = preview.Impact
	if in.OnlyIfDepleted {
		fields["条件"] = "当前额度已用尽，执行时若额度已恢复则不重置"
	}
	preview.Presentation = &SubscriptionPresentation{Action: in.Action, Fields: fields}
	return preview, nil
}

func (a SubscriptionManagementService) ConfirmSubscriptionChange(ctx context.Context, in ConfirmSubscriptionInput) (SubscriptionReceipt, error) {
	var empty SubscriptionReceipt
	if !a.grants.Manage {
		return empty, errInsightDenied
	}
	a.changes.mu.Lock()
	approval, ok := a.changes.pending[a.tokenID]
	if !ok || approval.operator != a.userID || approval.id != in.ConfirmationID {
		a.changes.mu.Unlock()
		return empty, model.ErrSubscriptionChanged
	}
	delete(a.changes.pending, a.tokenID)
	a.changes.mu.Unlock()
	if !in.Confirmed || !time.Now().Before(approval.expires) {
		return empty, model.ErrSubscriptionChanged
	}
	result, err := model.ApplySubscriptionAction(ctx, a.userID, a.tokenID, approval.target, approval.fingerprint, approval.expires)
	if err != nil {
		if errors.Is(err, model.ErrNotDepleted) {
			return empty, errors.New("额度已恢复或已到自动重置时间，未重置。")
		}
		if errors.Is(err, model.ErrSubscriptionChanged) || errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, model.ErrDuplicateSubscription) || errors.Is(err, model.ErrSubscriptionTarget) {
			return empty, model.ErrSubscriptionChanged
		}
		return empty, errors.New("Could not verify the change. Check the subscription before making a new request.")
	}
	action := "subscription." + result.Action
	operator := &model.AuditAdminInfo{AdminID: a.userID, AdminRole: a.role, AuthMethod: "access_token"}
	params := map[string]any{"target_user_id": result.UserID, "plan_id": result.PlanID, "subscription_id": result.SubscriptionID, "advance_reset_time": approval.target.AdvanceResetTime, "source": "mcp"}
	if approval.target.OnlyIfDepleted {
		params["only_if_depleted"] = true
	}
	if result.PreviousSubscriptionID > 0 {
		params["previous_subscription_id"] = result.PreviousSubscriptionID
		params["previous_plan_id"] = approval.target.PlanID
	}
	fields := approval.fields
	if result.EndTime > 0 {
		fields["到期时间"] = time.Unix(result.EndTime, 0).In(reportLocation).Format(time.DateTime) + "（北京时间）"
	}
	model.RecordOperationAuditLog(a.userID, a.role, common.LogText("Subscription updated"), "", action, params, operator, nil)
	if result.Action == "reset" {
		model.RecordOperationAuditLog(result.UserID, a.role, common.LogText("Subscription quota reset"), "", "subscription.user_quota_reset",
			map[string]any{"plan_id": result.PlanID, "subscription_id": result.SubscriptionID}, operator, nil)
	}
	return SubscriptionReceipt{SubscriptionChangeResult: result, Presentation: SubscriptionPresentation{Action: result.Action, Fields: fields}}, nil
}
