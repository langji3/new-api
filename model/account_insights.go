package model

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// PlanOption deliberately excludes provider IDs and account routing settings.
type PlanOption struct {
	ID                      int     `json:"id"`
	Title                   string  `json:"title"`
	Enabled                 bool    `json:"enabled"`
	PriceAmount             float64 `json:"price_amount"`
	Currency                string  `json:"currency"`
	DurationUnit            string  `json:"duration_unit"`
	DurationValue           int     `json:"duration_value"`
	CustomSeconds           int64   `json:"custom_seconds,omitempty"`
	TotalAmount             int64   `json:"total_amount"`
	QuotaResetPeriod        string  `json:"quota_reset_period"`
	QuotaResetCustomSeconds int64   `json:"quota_reset_custom_seconds,omitempty"`
}

func GetPlanOptions(ctx context.Context, includeDisabled bool, offset, limit int) ([]PlanOption, error) {
	rows := []PlanOption{}
	q := DB.WithContext(ctx).Model(&SubscriptionPlan{})
	if !includeDisabled {
		q = q.Where("enabled = ?", true)
	}
	err := q.Select("id", "title", "enabled", "price_amount", "currency", "duration_unit", "duration_value", "custom_seconds", "total_amount", "quota_reset_period", "quota_reset_custom_seconds").
		Order("sort_order desc, id desc").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, err
}

type SubscriptionSnapshot struct {
	ActiveCount   int
	DistinctPlans int
	Subscriptions []UserSubscription
	Titles        map[int]string
}

// Count distinct active plans across pages. Look up names in one bounded batch.
func GetSubscriptionSnapshot(ctx context.Context, userID, planID int, now int64, history bool, offset, limit int) (SubscriptionSnapshot, error) {
	var snapshot SubscriptionSnapshot
	q := DB.WithContext(ctx).Model(&UserSubscription{}).Where("user_id = ?", userID)
	if planID > 0 {
		q = q.Where("plan_id = ?", planID)
	}
	active := q.Session(&gorm.Session{}).Where("status = ? AND end_time > ?", "active", now)
	var stats struct {
		ActiveCount   int
		DistinctPlans int
	}
	err := active.Session(&gorm.Session{}).Select("COUNT(*) AS active_count, COUNT(DISTINCT plan_id) AS distinct_plans").Scan(&stats).Error
	if err != nil {
		return snapshot, err
	}
	snapshot.ActiveCount, snapshot.DistinctPlans = stats.ActiveCount, stats.DistinctPlans
	if !history {
		q = active
	}
	err = q.Select("id", "plan_id", "status", "amount_total", "amount_used", "end_time", "next_reset_time", "allow_wallet_overflow").
		Order("end_time desc, id desc").Offset(offset).Limit(limit).Find(&snapshot.Subscriptions).Error
	if err != nil || len(snapshot.Subscriptions) == 0 {
		return snapshot, err
	}
	ids := make([]int, 0, len(snapshot.Subscriptions))
	for i := range snapshot.Subscriptions {
		ids = append(ids, snapshot.Subscriptions[i].PlanId)
	}
	var plans []SubscriptionPlan
	if err := DB.WithContext(ctx).Select("id", "title").Where("id IN ?", ids).Find(&plans).Error; err != nil {
		return snapshot, err
	}
	snapshot.Titles = make(map[int]string, len(plans))
	for i := range plans {
		snapshot.Titles[plans[i].Id] = plans[i].Title
	}
	return snapshot, nil
}

type ModelSpend struct {
	Percent   float64 `json:"percent" gorm:"-"`
	ModelName string  `json:"model_name"`
	Requests  int64   `json:"requests"`
	Spent     int64   `json:"spent_quota"`
}
type UsageTotals struct {
	Quota            int64 `json:"total_quota"`
	Requests         int64 `json:"total_requests"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}
type ConsumptionSummary struct {
	UsageTotals
	Top []ModelSpend `json:"top_models"`
}

// Exactly one scope is required. All reports use the same half-open interval.
type ConsumptionFilter struct {
	Start, End        int64
	UserID, ChannelID int
	Site              bool
}

func (f ConsumptionFilter) logs(ctx context.Context) *gorm.DB {
	q := LOG_DB.WithContext(ctx).Table("logs").Where("type = ? AND created_at >= ? AND created_at < ?", LogTypeConsume, f.Start, f.End)
	switch {
	case f.Site && f.UserID == 0 && f.ChannelID == 0:
		return q
	case !f.Site && f.UserID > 0 && f.ChannelID == 0:
		return q.Where("user_id = ?", f.UserID)
	case !f.Site && f.ChannelID > 0 && f.UserID == 0:
		return q.Where("channel_id = ?", f.ChannelID)
	default:
		return q.Where("1 = 0")
	}
}

// Public summaries never load individual requests or private model names.
func (f ConsumptionFilter) UsageTotals(ctx context.Context) (UsageTotals, error) {
	var v UsageTotals
	err := f.logs(ctx).Select("COALESCE(SUM(quota),0), COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0)").
		Row().Scan(&v.Quota, &v.Requests, &v.PromptTokens, &v.CompletionTokens)
	return v, err
}

// Stream per-model totals while retaining only the highest spenders.
func (f ConsumptionFilter) Summarize(ctx context.Context, limit int) (ConsumptionSummary, error) {
	summary := ConsumptionSummary{Top: []ModelSpend{}}
	rows, err := f.logs(ctx).Select("COALESCE(model_name, '') AS model_label, COUNT(*) AS requests, COALESCE(SUM(quota), 0) AS spent, COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0)").
		Group("model_name").Order("spent DESC, model_label ASC").Rows()
	if err != nil {
		return summary, err
	}
	defer rows.Close()
	for rows.Next() {
		var item ModelSpend
		var prompt, completion int64
		if err := rows.Scan(&item.ModelName, &item.Requests, &item.Spent, &prompt, &completion); err != nil {
			return summary, err
		}
		summary.Requests += item.Requests
		summary.Quota += item.Spent
		summary.PromptTokens += prompt
		summary.CompletionTokens += completion
		if len(summary.Top) < limit {
			summary.Top = append(summary.Top, item)
		}
	}
	return summary, rows.Err()
}

type UsageSample struct {
	CreatedAt int64  `json:"time"`
	ModelName string `json:"model"`
	Quota     int    `json:"quota"`
}

func (f ConsumptionFilter) Recent(ctx context.Context, limit int) ([]UsageSample, error) {
	var samples []UsageSample
	err := f.logs(ctx).Select("created_at", "model_name", "quota").
		Order("created_at desc, id desc").Limit(limit).Find(&samples).Error
	return samples, err
}

type ChannelMemberSpend struct {
	UserID   int    `json:"user_id"`
	Username string `json:"username,omitempty"`
	Quota    int64  `json:"quota"`
	Requests int64  `json:"requests"`
}

// Group by stable user ID, so a rename never splits the same member.
func (f ConsumptionFilter) ChannelMembers(ctx context.Context, visit func(ChannelMemberSpend)) error {
	if f.ChannelID <= 0 {
		return errors.New("missing channel")
	}
	rows, err := f.logs(ctx).Select("COALESCE(user_id,0), COALESCE(MAX(username),''), COALESCE(SUM(quota), 0) AS spent, COUNT(*)").
		Group("user_id").Order("spent DESC, user_id ASC").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item ChannelMemberSpend
		if err := rows.Scan(&item.UserID, &item.Username, &item.Quota, &item.Requests); err != nil {
			return err
		}
		visit(item)
	}
	return rows.Err()
}

type ChannelSpend struct {
	Percent   float64 `json:"percent" gorm:"-"`
	ChannelID int     `json:"channel_id"`
	Spent     int64   `json:"spent_quota"`
	Requests  int64   `json:"requests"`
}

func (f ConsumptionFilter) TopChannels(ctx context.Context, limit int) ([]ChannelSpend, error) {
	channels := []ChannelSpend{}
	err := f.logs(ctx).Select("channel_id, COALESCE(SUM(quota),0) AS spent, COUNT(*) AS requests").
		Group("channel_id").Order("spent DESC, channel_id ASC").Limit(limit).Scan(&channels).Error
	return channels, err
}

func (f ConsumptionFilter) Totals(ctx context.Context) (quota, requests int64, err error) {
	err = f.logs(ctx).Select("COALESCE(SUM(quota),0), COUNT(*)").Row().Scan(&quota, &requests)
	return
}

func GetSiteRequestRates(ctx context.Context, end int64) (Stat, error) {
	var rates Stat
	err := LOG_DB.WithContext(ctx).Table("logs").
		Select("COUNT(*) AS rpm, COALESCE(SUM(prompt_tokens), 0) + COALESCE(SUM(completion_tokens), 0) AS tpm").
		Where("type = ? AND created_at >= ? AND created_at < ?", LogTypeConsume, end-60, end).Scan(&rates).Error
	return rates, err
}

func EnabledModelsForGroups(ctx context.Context, groups []string) ([]string, error) {
	names := []string{}
	if len(groups) == 0 {
		return names, nil
	}
	err := DB.WithContext(ctx).Model(&Ability{}).Where(commonGroupCol+" IN ? AND enabled = ?", groups, true).
		Distinct("model").Order("model").Pluck("model", &names).Error
	return names, err
}
