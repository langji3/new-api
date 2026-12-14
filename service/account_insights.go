package service

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// BusinessServices is scoped to one authenticated request. No service reads
// credentials or identities from model arguments.
type BusinessServices struct {
	PersonalUsageService
	SubscriptionManagementService
	ChannelSettlementService
	ModelDiscoveryService
	SiteAnalysisService
}
type businessCaller struct {
	userID, tokenID, role int
	grants                InsightPermissions
}
type PersonalUsageService struct{ businessCaller }
type SubscriptionManagementService struct {
	businessCaller
	changes *SubscriptionApprovals
}
type ChannelSettlementService struct{ businessCaller }
type ModelDiscoveryService struct{ businessCaller }
type SiteAnalysisService struct{ businessCaller }

type InsightPermissions struct {
	Wallet, Usage, Billing, Manage, SiteUsage, Models bool
}

func NewBusinessServices(id, tokenID, role int, scopes []string, changes *SubscriptionApprovals) BusinessServices {
	if id <= 0 || tokenID <= 0 || role < common.RoleCommonUser || !common.IsValidateRole(role) {
		return BusinessServices{}
	}
	admin := role >= common.RoleAdminUser
	billing := admin && AccessTokenScopeGranted(scopes, "billing:read")
	actor := businessCaller{userID: id, tokenID: tokenID, role: role, grants: InsightPermissions{
		Wallet:    AccessTokenScopeGranted(scopes, "wallet:read"),
		Usage:     AccessTokenScopeGranted(scopes, "usage:read"),
		Billing:   billing,
		Manage:    billing && changes != nil && AccessTokenScopeGranted(scopes, "billing:write"),
		SiteUsage: admin && AccessTokenScopeGranted(scopes, "log:read"),
		Models:    AccessTokenScopeGranted(scopes, "profile:read"),
	}}
	return BusinessServices{PersonalUsageService{actor}, SubscriptionManagementService{actor, changes}, ChannelSettlementService{actor}, ModelDiscoveryService{actor}, SiteAnalysisService{actor}}
}
func (a BusinessServices) Permissions() InsightPermissions { return a.PersonalUsageService.grants }

var (
	errInsightDenied = errors.New("This report is not available to the caller.")
	errInsightQuery  = errors.New("The requested data is temporarily unavailable.")
	errInsightInput  = errors.New("Invalid query parameters.")
)

const (
	insightPageSize  = 8
	maxInsightOffset = 10000
)

type InsightPageInput struct {
	Offset int `json:"offset,omitempty" jsonschema:"Zero-based offset from 0 to 10000. Follow next_offset if present."`
}
type InsightPage[T any] struct {
	Items      []T `json:"items"`
	NextOffset int `json:"next_offset,omitempty"`
}

func insightPage[T any](rows []T, offset int) InsightPage[T] {
	p := InsightPage[T]{Items: rows[:min(insightPageSize, len(rows))]}
	if len(rows) > insightPageSize && offset+insightPageSize <= maxInsightOffset {
		p.NextOffset = offset + insightPageSize
	}
	return p
}

func (a SubscriptionManagementService) ComparePlans(ctx context.Context, in InsightPageInput) (InsightPage[model.PlanOption], error) {
	var empty InsightPage[model.PlanOption]
	if !a.grants.Wallet && !a.grants.Billing {
		return empty, errInsightDenied
	}
	if in.Offset < 0 || in.Offset > maxInsightOffset {
		return empty, errInsightInput
	}
	if !a.grants.Billing && !operation_setting.IsPaymentComplianceConfirmed() {
		return InsightPage[model.PlanOption]{Items: []model.PlanOption{}}, nil
	}
	plans, err := model.GetPlanOptions(ctx, a.grants.Billing, in.Offset, insightPageSize+1)
	if err != nil {
		return empty, errInsightQuery
	}
	return insightPage(plans, in.Offset), nil
}

type AllowanceReport struct {
	AsOf          int64                      `json:"as_of"`
	Active        int                        `json:"active_count"`
	Overlap       bool                       `json:"overlapping_same_plan"`
	Subscriptions InsightPage[AllowanceItem] `json:"subscriptions"`
}
type AllowanceItem struct {
	SubscriptionID int    `json:"subscription_id"`
	PlanID         int    `json:"plan_id"`
	PlanTitle      string `json:"plan_title,omitempty"`
	Status         string `json:"status"`
	Used           int64  `json:"used"`
	Total          int64  `json:"total"`
	Remaining      *int64 `json:"remaining,omitempty"`
	Unlimited      bool   `json:"unlimited"`
	NextReset      int64  `json:"next_reset_time,omitempty"`
	Expires        int64  `json:"end_time"`
	WalletOverflow bool   `json:"allow_wallet_overflow"`
}
type MyAllowance struct {
	Wallet     int             `json:"wallet_quota"`
	Preference string          `json:"billing_preference"`
	Plans      AllowanceReport `json:"plans"`
}

func (a PersonalUsageService) CheckMyAllowance(ctx context.Context, in InsightPageInput) (MyAllowance, error) {
	if !a.grants.Wallet {
		return MyAllowance{}, errInsightDenied
	}
	if in.Offset < 0 || in.Offset > maxInsightOffset {
		return MyAllowance{}, errInsightInput
	}
	quota, err := model.GetUserQuota(a.userID, true)
	if err != nil {
		return MyAllowance{}, errInsightQuery
	}
	setting, err := model.GetUserSetting(a.userID, true)
	if err != nil {
		return MyAllowance{}, errInsightQuery
	}
	plans, err := subscriptionHealth(ctx, a.userID, 0, in.Offset, false)
	if err != nil {
		return MyAllowance{}, err
	}
	return MyAllowance{Wallet: quota, Preference: common.NormalizeBillingPreference(setting.BillingPreference), Plans: plans}, nil
}

type SubscriptionDiagnosisInput struct {
	UserID int `json:"user_id" jsonschema:"Positive New API user ID"`
	PlanID int `json:"plan_id,omitempty" jsonschema:"Optional plan ID to investigate"`
	Offset int `json:"offset,omitempty" jsonschema:"Follow next_offset if present"`
}

func (a SubscriptionManagementService) DiagnoseUserSubscription(ctx context.Context, in SubscriptionDiagnosisInput) (AllowanceReport, error) {
	if !a.grants.Billing {
		return AllowanceReport{}, errInsightDenied
	}
	if in.UserID <= 0 || int64(in.UserID) > 9007199254740991 || in.PlanID < 0 || int64(in.PlanID) > 9007199254740991 || in.Offset < 0 || in.Offset > maxInsightOffset {
		return AllowanceReport{}, errInsightInput
	}
	return subscriptionHealth(ctx, in.UserID, in.PlanID, in.Offset, true)
}

// A due reset has not necessarily been applied. Never mutate the subscription
// or report a fresh balance until New API has actually performed the reset.
func subscriptionHealth(ctx context.Context, userID, planID, offset int, history bool) (AllowanceReport, error) {
	now := common.GetTimestamp()
	snapshot, err := model.GetSubscriptionSnapshot(ctx, userID, planID, now, history, offset, insightPageSize+1)
	if err != nil {
		return AllowanceReport{}, errInsightQuery
	}
	items := make([]AllowanceItem, 0, len(snapshot.Subscriptions))
	for i := range snapshot.Subscriptions {
		sub := &snapshot.Subscriptions[i]
		item := AllowanceItem{SubscriptionID: sub.Id, PlanID: sub.PlanId, PlanTitle: snapshot.Titles[sub.PlanId], Used: sub.AmountUsed, Total: sub.AmountTotal,
			Unlimited: sub.AmountTotal == 0, Expires: sub.EndTime, WalletOverflow: sub.AllowWalletOverflow, Status: sub.Status}
		if sub.Status == "active" && sub.EndTime > now {
			item.NextReset = sub.NextResetTime
		}
		switch {
		case sub.Status != "active":
		case sub.EndTime <= now:
			item.Status = "expired"
		case sub.NextResetTime > 0 && sub.NextResetTime <= now:
			item.Status = "reset_due"
		case !item.Unlimited:
			item.Remaining = new(max(int64(0), sub.AmountTotal-sub.AmountUsed))
			if *item.Remaining == 0 {
				item.Status = "depleted"
			}
		}
		items = append(items, item)
	}
	return AllowanceReport{AsOf: now, Active: snapshot.ActiveCount, Overlap: snapshot.ActiveCount > snapshot.DistinctPlans, Subscriptions: insightPage(items, offset)}, nil
}
