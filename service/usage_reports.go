package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

var reportLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*3600)
	}
	return loc
}()

type ReportPeriod struct {
	Period string `json:"period,omitempty" jsonschema:"北京时间。today 默认今天，yesterday 昨天，this_week 本周，this_month 本月，last_month 上个完整自然月，last_month_rolling 最近一个月，last_7_days 近七天，custom 自定起止。"`
	Start  string `json:"start,omitempty" jsonschema:"Inclusive Beijing time YYYY-MM-DD or YYYY-MM-DD HH:MM[:SS]"`
	End    string `json:"end,omitempty" jsonschema:"Exclusive Beijing time. For a whole day use the following midnight."`
}

type ReportWindow struct {
	From  int64  `json:"from"`
	To    int64  `json:"end_exclusive"`
	Start string `json:"start_time"`
	End   string `json:"end_time_exclusive"`
}

func parseReportTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.DateOnly, "2006-01-02 15:04", time.DateTime} {
		if at, err := time.ParseInLocation(layout, raw, reportLocation); err == nil && at.Format(layout) == raw {
			return at, nil
		}
	}
	return time.Time{}, errors.New("Use Beijing dates or timestamps. The end is exclusive.")
}
func (p ReportPeriod) window(now time.Time, limit int64) (ReportWindow, error) {
	now = now.In(reportLocation)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, reportLocation)
	start, end := midnight, now.Truncate(time.Second).Add(time.Second)
	if p.Start != "" || p.End != "" {
		if p.Period != "" && p.Period != "custom" {
			return ReportWindow{}, errInsightInput
		}
		p.Period = "custom"
	}
	switch p.Period {
	case "", "today":
	case "yesterday":
		start, end = midnight.AddDate(0, 0, -1), midnight
	case "this_week":
		start = midnight.AddDate(0, 0, -(int(midnight.Weekday())+6)%7)
	case "this_month":
		start = midnight.AddDate(0, 0, 1-now.Day())
	case "last_month":
		end = midnight.AddDate(0, 0, 1-now.Day())
		start = end.AddDate(0, -1, 0)
	case "last_month_rolling":
		// Clamp March 31 to February 28/29 rather than normalizing to March.
		last := midnight.AddDate(0, 0, -now.Day())
		start = time.Date(last.Year(), last.Month(), min(now.Day(), last.Day()), now.Hour(), now.Minute(), now.Second(), 0, reportLocation)
	case "last_7_days":
		start = end.AddDate(0, 0, -7)
	case "custom":
		var err error
		if start, err = parseReportTime(p.Start); err != nil {
			return ReportWindow{}, err
		}
		if end, err = parseReportTime(p.End); err != nil {
			return ReportWindow{}, err
		}
	default:
		return ReportWindow{}, errInsightInput
	}
	if !end.After(start) || start.Unix() < 0 || end.Unix()-start.Unix() > limit {
		return ReportWindow{}, fmt.Errorf("Invalid interval. End must follow start and the maximum is %d days.", limit/86400)
	}
	return ReportWindow{From: start.Unix(), To: end.Unix(), Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339)}, nil
}

func quotaDisplay(q int64) string {
	if common.QuotaPerUnit <= 0 || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) || int64(int(q)) != q {
		return fmt.Sprintf("%d quota", q)
	}
	return logger.FormatQuota(int(q))
}

type SpendingReport struct {
	Window ReportWindow `json:"window"`
	model.ConsumptionSummary
	Formatted string              `json:"formatted"`
	Recent    []model.UsageSample `json:"recent_calls,omitempty"`
}

func quotaPercent(amount, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return math.Round(float64(amount)/float64(total)*10000) / 100
}

func spendingReport(w ReportWindow, totals model.ConsumptionSummary) SpendingReport {
	for i := range totals.Top {
		totals.Top[i].Percent = quotaPercent(totals.Top[i].Spent, totals.Quota)
	}
	return SpendingReport{Window: w, ConsumptionSummary: totals, Formatted: quotaDisplay(totals.Quota)}
}

type UsageInput struct {
	ReportPeriod
	Username   string `json:"username,omitempty" jsonschema:"站内账号名。管理查询也可给显示名，重名后按选项补 user_id。"`
	UserID     int    `json:"user_id,omitempty" jsonschema:"Only for an administrator selecting a specific user."`
	PublicOnly bool   `json:"public_only,omitempty" jsonschema:"Exact username required. Totals only, no per-model or call details."`
}

type UsageSummary struct {
	Window ReportWindow `json:"window"`
	model.UsageTotals
	Formatted string `json:"formatted"`
}

type UsageAnalysis struct {
	Username  string                 `json:"username,omitempty"`
	Selection *model.TargetSelection `json:"selection,omitempty"`
	Summary   *UsageSummary          `json:"summary,omitempty"`
	Report    *SpendingReport        `json:"report,omitempty"`
}

func (a PersonalUsageService) AnalyzeUsage(ctx context.Context, in UsageInput) (UsageAnalysis, error) {
	var result UsageAnalysis
	name := strings.TrimSpace(in.Username)
	targeted := in.UserID != 0 || in.Username != "" || in.PublicOnly
	if (targeted && !a.grants.SiteUsage) || (!targeted && !a.grants.Usage) {
		return result, errInsightDenied
	}
	if in.UserID < 0 || int64(in.UserID) > 9007199254740991 || len(in.Username) > 512 ||
		(in.Username != "" && name == "") || (in.PublicOnly && in.UserID != 0) {
		return result, errInsightInput
	}
	w, err := in.window(time.Now(), operation_setting.GetLogSetting().MaxRangeSeconds())
	if err != nil {
		return result, err
	}
	f := model.ConsumptionFilter{Start: w.From, End: w.To, UserID: a.userID}
	if in.PublicOnly && name == "" {
		result.Selection = model.MissingInput("username", "查询对象的完整站内账号名")
		return result, nil
	}
	if targeted {
		var account model.AccountTarget
		if in.PublicOnly {
			account, err = model.ResolveUsageUsername(ctx, name)
		} else {
			account, err = model.ResolveAccountTarget(ctx, in.UserID, name)
		}
		if errors.As(err, &result.Selection) {
			return result, nil
		}
		if err != nil {
			return result, errInsightQuery
		}
		f.UserID, result.Username = account.ID, account.Username
	}
	if in.PublicOnly {
		total, err := f.UsageTotals(ctx)
		if err != nil {
			return UsageAnalysis{}, errInsightQuery
		}
		result.Summary = &UsageSummary{Window: w, UsageTotals: total, Formatted: quotaDisplay(total.Quota)}
		return result, nil
	}
	totals, err := f.Summarize(ctx, 8)
	if err != nil {
		return UsageAnalysis{}, errInsightQuery
	}
	recent, err := f.Recent(ctx, 5)
	if err != nil {
		return UsageAnalysis{}, errInsightQuery
	}
	report := spendingReport(w, totals)
	report.Recent = recent
	result.Report = &report
	return result, nil
}

type SettlementInput struct {
	ReportPeriod
	ChannelID   int    `json:"channel_id,omitempty" jsonschema:"Channel ID or provide channel_name"`
	ChannelName string `json:"channel_name,omitempty" jsonschema:"Exact channel name. Supply channel_id to disambiguate."`
	MemberIDs   []int  `json:"member_ids,omitempty" jsonschema:"Optional New API user IDs to allocate. Everyone else is grouped under other. Omit for all users."`
	Offset      int    `json:"offset,omitempty" jsonschema:"Follow next_offset for more members."`
}

type SettlementShare struct {
	model.ChannelMemberSpend
	Formatted string  `json:"formatted"`
	Percent   float64 `json:"percent"`
}
type ChannelSettlement struct {
	ChannelID   int    `json:"channel_id"`
	ChannelName string `json:"channel_name,omitempty"`
	SpendingReport
	MemberCount int                          `json:"member_count"`
	Members     InsightPage[SettlementShare] `json:"members"`
	Other       SettlementShare              `json:"other"`
}

type SettlementResult struct {
	Report    *ChannelSettlement     `json:"report,omitempty"`
	Selection *model.TargetSelection `json:"selection,omitempty"`
}

func shareOf(item model.ChannelMemberSpend, total int64) SettlementShare {
	share := SettlementShare{ChannelMemberSpend: item, Formatted: quotaDisplay(item.Quota)}
	if total > 0 {
		share.Percent = quotaPercent(item.Quota, total)
	}
	return share
}
func (a ChannelSettlementService) SettleChannelUsage(ctx context.Context, in SettlementInput) (SettlementResult, error) {
	var result SettlementResult
	if !a.grants.SiteUsage {
		return result, errInsightDenied
	}
	in.ChannelName = strings.TrimSpace(in.ChannelName)
	if in.ChannelID < 0 || (in.ChannelID == 0 && in.ChannelName == "") || len(in.ChannelName) > 512 || int64(in.ChannelID) > 9007199254740991 || len(in.MemberIDs) > 200 || in.Offset < 0 || in.Offset > maxInsightOffset {
		return result, errInsightInput
	}
	selected := make(map[int]bool, len(in.MemberIDs))
	for _, id := range in.MemberIDs {
		if id <= 0 || int64(id) > 9007199254740991 || selected[id] {
			return result, errInsightInput
		}
		selected[id] = true
	}
	w, err := in.window(time.Now(), 366*86400)
	if err != nil {
		return result, err
	}
	in.ChannelID, err = model.ResolveChannelTarget(ctx, in.ChannelID, in.ChannelName)
	if errors.As(err, &result.Selection) {
		return result, nil
	}
	if err != nil {
		return result, errInsightQuery
	}
	f := model.ConsumptionFilter{Start: w.From, End: w.To, ChannelID: in.ChannelID}
	totals, err := f.Summarize(ctx, 8)
	if err != nil {
		return result, errInsightQuery
	}
	report := &ChannelSettlement{ChannelID: in.ChannelID, ChannelName: in.ChannelName, SpendingReport: spendingReport(w, totals)}
	members := []SettlementShare{}
	var other model.ChannelMemberSpend
	var counted, requests int64
	err = f.ChannelMembers(ctx, func(item model.ChannelMemberSpend) {
		counted += item.Quota
		requests += item.Requests
		if item.UserID <= 0 || len(selected) > 0 && !selected[item.UserID] {
			other.Quota += item.Quota
			other.Requests += item.Requests
			return
		}
		if report.MemberCount >= in.Offset && len(members) <= insightPageSize {
			members = append(members, shareOf(item, totals.Quota))
		}
		report.MemberCount++
	})
	if err != nil {
		return result, errInsightQuery
	}
	if counted != totals.Quota || requests != totals.Requests {
		return result, errors.New("Channel usage changed while reading. Repeat the report.")
	}
	report.Members = insightPage(members, in.Offset)
	report.Other = shareOf(other, totals.Quota)
	result.Report = report
	return result, nil
}

type SiteActivity struct {
	SpendingReport
	TopChannels        []model.ChannelSpend `json:"top_channels"`
	PreviousQuota      int64                `json:"previous_quota"`
	PreviousRequests   int64                `json:"previous_requests"`
	QuotaChangePercent *float64             `json:"quota_change_percent,omitempty"`
	RPM                int                  `json:"current_requests_last_minute"`
	TPM                int                  `json:"current_tokens_last_minute"`
}

func (a SiteAnalysisService) ReviewSiteActivity(ctx context.Context, in ReportPeriod) (SiteActivity, error) {
	if !a.grants.SiteUsage {
		return SiteActivity{}, errInsightDenied
	}
	now := time.Now()
	w, err := in.window(now, 366*86400)
	if err != nil {
		return SiteActivity{}, err
	}
	f := model.ConsumptionFilter{Start: w.From, End: w.To, Site: true}
	totals, err := f.Summarize(ctx, 8)
	if err != nil {
		return SiteActivity{}, errInsightQuery
	}
	channels, err := f.TopChannels(ctx, 8)
	if err != nil {
		return SiteActivity{}, errInsightQuery
	}
	previous := model.ConsumptionFilter{Start: w.From - (w.To - w.From), End: w.From, Site: true}
	quota, requests, err := previous.Totals(ctx)
	if err != nil {
		return SiteActivity{}, errInsightQuery
	}
	rates, err := model.GetSiteRequestRates(ctx, now.Unix()+1)
	if err != nil {
		return SiteActivity{}, errInsightQuery
	}
	for i := range channels {
		channels[i].Percent = quotaPercent(channels[i].Spent, totals.Quota)
	}
	report := SiteActivity{SpendingReport: spendingReport(w, totals), TopChannels: channels,
		PreviousQuota: quota, PreviousRequests: requests, RPM: rates.Rpm, TPM: rates.Tpm}
	if quota > 0 {
		report.QuotaChangePercent = new(math.Round((float64(totals.Quota)/float64(quota)-1)*10000) / 100)
	}
	return report, nil
}

type DiscoveryInput struct {
	Query  string `json:"query,omitempty" jsonschema:"Optional exact name or part of a model name, case-insensitive"`
	Group  string `json:"group,omitempty" jsonschema:"Optional usable group or auto"`
	Offset int    `json:"offset,omitempty"`
}
type AvailableModels struct {
	Count      int      `json:"count"`
	Models     []string `json:"models"`
	NextOffset int      `json:"next_offset,omitempty"`
}

func (a ModelDiscoveryService) DiscoverModels(ctx context.Context, in DiscoveryInput) (AvailableModels, error) {
	if !a.grants.Models {
		return AvailableModels{}, errInsightDenied
	}
	if in.Offset < 0 || in.Offset > maxInsightOffset || len(in.Query) > 128 || len(in.Group) > 128 {
		return AvailableModels{}, errInsightInput
	}
	group, err := model.GetUserGroup(a.userID, true)
	if err != nil {
		return AvailableModels{}, errInsightQuery
	}
	usable := GetUserUsableGroups(group)
	if in.Group != "" {
		if _, ok := usable[in.Group]; !ok {
			return AvailableModels{}, errInsightDenied
		}
	}
	var groups []string
	for name := range usable {
		if in.Group != "" && name != in.Group {
			continue
		}
		if name == "auto" {
			groups = append(groups, GetUserAutoGroup(group)...)
		} else {
			groups = append(groups, name)
		}
	}
	names, err := model.EnabledModelsForGroups(ctx, groups)
	if err != nil {
		return AvailableModels{}, errInsightQuery
	}
	query := strings.ToLower(strings.TrimSpace(in.Query))
	names = slices.DeleteFunc(names, func(name string) bool { return name == "" || !strings.Contains(strings.ToLower(name), query) })
	start := min(in.Offset, len(names))
	stop := min(start+40, len(names))
	report := AvailableModels{Count: len(names), Models: names[start:stop]}
	if stop < len(names) && stop <= maxInsightOffset {
		report.NextOffset = stop
	}
	return report, nil
}
