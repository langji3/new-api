package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
)

type SubscriptionAction struct {
	Action           string `json:"action"`
	UserID           int    `json:"user_id" jsonschema:"Target New API user ID"`
	PlanID           int    `json:"plan_id" jsonschema:"Selected plan ID"`
	SubscriptionID   int    `json:"subscription_id,omitempty"`
	NewPlanID        int    `json:"new_plan_id,omitempty"`
	AdvanceResetTime bool   `json:"advance_reset_time,omitempty" jsonschema:"Only for reset. False preserves the original renewal schedule."`
	OnlyIfDepleted   bool   `json:"only_if_depleted,omitempty"`
}

var (
	ErrSelectUser            = errors.New("Select an exact account by user ID.")
	ErrSelectPlan            = errors.New("Select a unique plan by plan ID.")
	ErrSubscriptionTarget    = errors.New("Check the user, plan and exact subscription ID. The selected action is unavailable.")
	ErrSubscriptionChanged   = errors.New("The preview has expired or the subscription changed. Request a new preview.")
	ErrNotDepleted           = errors.New("The subscription is not depleted or a scheduled reset is due.")
	ErrDuplicateSubscription = errors.New("The user already has an active subscription to this plan.")
)

type SubscriptionChangeState struct {
	Plan         SubscriptionPlan
	NewPlan      *SubscriptionPlan
	Subscription UserSubscription
	Username     string
	Group        string
}

// Resolve names only when unique. Do not guess between accounts, plans
// or two active purchases of the same plan.
func ResolveSubscriptionAction(ctx context.Context, action SubscriptionAction, username, title, newTitle string) (SubscriptionAction, error) {
	db := DB.WithContext(ctx)
	user, err := ResolveAccountTarget(ctx, action.UserID, username)
	if err != nil {
		return action, err
	}
	action.UserID = user.ID
	action.PlanID, err = resolvePlanID(db, action.PlanID, title, "plan_id")
	if err != nil {
		return action, err
	}
	action.NewPlanID, err = resolvePlanID(db, action.NewPlanID, newTitle, "new_plan_id")
	if err != nil {
		return action, err
	}
	if action.Action == "bind" {
		if action.PlanID <= 0 {
			return action, ErrSelectPlan
		}
		return action, nil
	}
	var subs []UserSubscription
	q := db.Select("id", "plan_id", "end_time", "amount_used").Where("user_id = ?", action.UserID)
	if action.PlanID > 0 {
		q = q.Where("plan_id = ?", action.PlanID)
	}
	if action.SubscriptionID > 0 {
		q = q.Where("id = ?", action.SubscriptionID)
	}
	if action.Action != "delete" {
		q = q.Where("status = ? AND end_time > ?", "active", GetDBTimestamp())
	}
	if err := q.Order("id").Limit(targetLimit + 1).Find(&subs).Error; err != nil {
		return action, err
	}
	if len(subs) == 0 {
		return action, ErrSubscriptionTarget
	}
	if len(subs) > 1 {
		return action, subscriptionOptions(ctx, subs)
	}
	action.SubscriptionID, action.PlanID = subs[0].Id, subs[0].PlanId
	return action, nil
}

// Include the period wherever the operator must distinguish equal plan titles.
func (p SubscriptionPlan) DurationLabel() string {
	if p.DurationUnit == SubscriptionDurationCustom && p.CustomSeconds > 0 {
		return fmt.Sprintf("%d 秒", p.CustomSeconds)
	}
	unit := map[string]string{SubscriptionDurationYear: "年", SubscriptionDurationMonth: "个月", SubscriptionDurationDay: "天", SubscriptionDurationHour: "小时"}[p.DurationUnit]
	if unit == "" || p.DurationValue <= 0 {
		return ""
	}
	return fmt.Sprintf("%d %s", p.DurationValue, unit)
}

func resolvePlanID(db *gorm.DB, id int, title, field string) (int, error) {
	if title == "" {
		return id, nil
	}
	var plans []SubscriptionPlan
	// Clients may omit spaces between Latin and Chinese words. Check every
	// matching variant together so even an exact spelling never hides a collision.
	q := db.Select("id", "title", "currency", "price_amount", "duration_unit", "duration_value", "custom_seconds").Where("LOWER(REPLACE(title, ' ', '')) = LOWER(REPLACE(?, ' ', ''))", title)
	if id > 0 {
		q = q.Where("id = ?", id)
	}
	if err := q.Order("id").Limit(targetLimit + 1).Find(&plans).Error; err != nil {
		return 0, err
	}
	if len(plans) != 1 {
		var options []TargetOption
		for _, plan := range plans {
			label := fmt.Sprintf("%s（%g %s）", plan.Title, plan.PriceAmount, plan.Currency)
			if term := plan.DurationLabel(); term != "" {
				label = fmt.Sprintf("%s（%s，%g %s）", plan.Title, term, plan.PriceAmount, plan.Currency)
			}
			options = append(options, TargetOption{ID: plan.Id, Label: label})
		}
		return 0, selectTarget(field, "套餐", options)
	}
	return plans[0].Id, nil
}

func (s SubscriptionChangeState) Fingerprint() ([32]byte, error) {
	data, err := common.Marshal(s)
	return sha256.Sum256(data), err
}

// Use the same definition for diagnosis, preview and the locked write. A
// scheduled reset can become due without any fields in the preview changing.
func (s UserSubscription) IsDepletedAt(now int64) bool {
	return s.Status == "active" && s.StartTime <= now && s.EndTime > now &&
		s.AmountTotal > 0 && s.AmountUsed >= s.AmountTotal &&
		(s.NextResetTime == 0 || s.NextResetTime > now)
}

// Read the current plan directly rather than trusting the display cache. The
// same selection is verified under locks immediately before the change.
func inspectSubscriptionAction(tx *gorm.DB, action SubscriptionAction, now int64, lock bool) (SubscriptionChangeState, error) {
	var state SubscriptionChangeState
	if action.OnlyIfDepleted && action.Action != "reset" {
		return state, ErrSubscriptionTarget
	}
	if lock {
		tx = lockForUpdate(tx).Session(&gorm.Session{})
	}
	var target User
	if err := tx.Select("id", "username", "group").First(&target, "id = ?", action.UserID).Error; err != nil {
		return state, err
	}
	state.Username, state.Group = target.Username, target.Group
	if err := tx.First(&state.Plan, "id = ?", action.PlanID).Error; err != nil {
		return state, err
	}
	if action.Action == "bind" || action.Action == "switch" || action.Action == "renew" {
		if !operation_setting.IsPaymentComplianceConfirmed() {
			return state, ErrSubscriptionTarget
		}
		plan := &state.Plan
		if action.Action == "switch" {
			if action.NewPlanID <= 0 || action.NewPlanID == action.PlanID {
				return state, ErrSubscriptionTarget
			}
			state.NewPlan = &SubscriptionPlan{}
			if err := tx.First(state.NewPlan, "id = ?", action.NewPlanID).Error; err != nil {
				return state, err
			}
			plan = state.NewPlan
		}
		if !plan.Enabled {
			return state, ErrSubscriptionTarget
		}
	}
	if action.Action == "bind" || action.Action == "switch" {
		planID := action.PlanID
		if action.Action == "switch" {
			planID = action.NewPlanID
		}
		var match UserSubscription
		result := tx.Select("id").Where("user_id = ? AND plan_id = ? AND status = ? AND end_time > ?", action.UserID, planID, "active", now).Limit(1).Find(&match)
		if result.Error != nil {
			return state, result.Error
		}
		if result.RowsAffected != 0 {
			return state, ErrDuplicateSubscription
		}
		if action.Action == "bind" {
			if action.SubscriptionID != 0 {
				return state, ErrSubscriptionTarget
			}
			return state, nil
		}
	}
	if action.SubscriptionID <= 0 {
		return state, ErrSubscriptionTarget
	}
	err := tx.Where("id = ? AND user_id = ? AND plan_id = ?", action.SubscriptionID, action.UserID, action.PlanID).First(&state.Subscription).Error
	if err != nil {
		return state, err
	}
	if action.Action != "delete" && (state.Subscription.Status != "active" || state.Subscription.EndTime <= now) {
		return state, ErrSubscriptionTarget
	}
	// GetDBTimestamp was sampled before waiting for row locks. Never use an
	// earlier timestamp for the final check after another writer releases them.
	if action.OnlyIfDepleted && !state.Subscription.IsDepletedAt(max(now, common.GetTimestamp())) {
		return state, ErrNotDepleted
	}
	return state, nil
}

func PreviewSubscriptionAction(ctx context.Context, action SubscriptionAction) (SubscriptionChangeState, error) {
	return inspectSubscriptionAction(DB.WithContext(ctx), action, GetDBTimestamp(), false)
}

type SubscriptionChangeResult struct {
	Summary                string `json:"summary"`
	PreviousSubscriptionID int    `json:"previous_subscription_id,omitempty"`
	EndTime                int64  `json:"end_time,omitempty"`
	SubscriptionID         int    `json:"subscription_id"`
	UserID                 int    `json:"user_id"`
	PlanID                 int    `json:"plan_id"`
	Action                 string `json:"action"`
	NextResetTime          int64  `json:"next_reset_time,omitempty"`
	NewGroup               string `json:"new_group,omitempty"`
}

func ApplySubscriptionAction(ctx context.Context, operator, tokenID int, action SubscriptionAction, expected [32]byte, expires time.Time) (SubscriptionChangeResult, error) {
	var result SubscriptionChangeResult
	now := GetDBTimestamp()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock users before the PAT, in the same order as token creation.
		var actor User
		if err := lockForUpdate(tx).Select("id", "role", "status").First(&actor, operator).Error; err != nil {
			return err
		}
		if actor.Role < common.RoleAdminUser || !common.IsValidateRole(actor.Role) || actor.Status != common.UserStatusEnabled {
			return ErrSubscriptionChanged
		}
		var token UserAccessToken
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", tokenID, operator).First(&token).Error; err != nil {
			return err
		}
		scopes := token.GetScopes()
		if !slices.Contains(scopes, "billing:read") || !slices.Contains(scopes, "billing:write") {
			return ErrSubscriptionChanged
		}
		state, err := inspectSubscriptionAction(tx, action, now, true)
		if err != nil {
			return err
		}
		actual, err := state.Fingerprint()
		if err != nil {
			return err
		}
		if actual != expected || !time.Now().Before(expires) || token.Expired(common.GetTimestamp()) {
			return ErrSubscriptionChanged
		}
		result = SubscriptionChangeResult{Action: action.Action, UserID: action.UserID, PlanID: action.PlanID, SubscriptionID: action.SubscriptionID}
		sub := &state.Subscription
		switch action.Action {
		case "cancel", "delete", "switch", "bind":
			plan := &state.Plan
			if action.Action != "bind" {
				if action.Action != "delete" {
					if err := tx.Model(sub).Updates(map[string]any{"status": "cancelled", "end_time": now, "updated_at": now}).Error; err != nil {
						return err
					}
				}
				result.NewGroup, err = downgradeUserGroupForSubscriptionTx(tx, sub, now)
				if err != nil {
					return err
				}
				if action.Action == "delete" {
					return tx.Delete(sub).Error
				}
				if action.Action == "cancel" {
					return nil
				}
				result.PreviousSubscriptionID = sub.Id
				plan = state.NewPlan
				result.PlanID = plan.Id
			}
			created, err := CreateUserSubscriptionFromPlanTx(tx, action.UserID, plan, "admin")
			if err != nil {
				return err
			}
			result.SubscriptionID = created.Id
			result.EndTime = created.EndTime
			result.NextResetTime = created.NextResetTime
			if created.PrevUserGroup != "" {
				result.NewGroup = created.UpgradeGroup
			}
		case "renew":
			end, err := calcPlanEndTime(time.Unix(sub.EndTime, 0), &state.Plan)
			if err != nil || end <= sub.EndTime {
				return ErrSubscriptionTarget
			}
			next := sub.NextResetTime
			if next == 0 {
				base := max(sub.StartTime, sub.LastResetTime)
				if base <= 0 {
					base = sub.EndTime
				}
				next = calcNextResetTime(time.Unix(base, 0), &state.Plan, end)
			}
			if err := tx.Model(sub).Updates(map[string]any{"end_time": end, "next_reset_time": next, "updated_at": now}).Error; err != nil {
				return err
			}
			result.EndTime, result.NextResetTime = end, next
		case "reset":
			if err := resetUserSubscriptionTx(tx, sub, &state.Plan, now, action.AdvanceResetTime); err != nil {
				return err
			}
			result.NextResetTime = sub.NextResetTime
		default:
			return ErrSubscriptionTarget
		}
		return nil
	})
	if err != nil {
		return SubscriptionChangeResult{}, err
	}
	if result.NewGroup != "" {
		refreshSubscriptionUserGroupCache(action.UserID, common.LogText("admin subscription update"))
	}
	return result, nil
}
