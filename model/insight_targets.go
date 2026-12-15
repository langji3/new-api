package model

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// A selection has no approval or account details beyond the fields needed
// to distinguish matches. The next request must resolve the chosen ID again.
type TargetSelection struct {
	Status  string         `json:"status"`
	Field   string         `json:"field"`
	Prompt  string         `json:"prompt,omitempty"`
	Label   string         `json:"label,omitempty"`
	Options []TargetOption `json:"options"`
	More    bool           `json:"more,omitempty"`
}

type TargetOption struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

func (s *TargetSelection) Error() string {
	if s.Status == "needs_input" {
		return "Missing " + s.Field
	}
	return s.Prompt
}

// Return a data requirement, leaving the wording of a follow-up to the client.
func MissingInput(field, label string) *TargetSelection {
	return &TargetSelection{Status: "needs_input", Field: field, Label: label, Options: []TargetOption{}}
}

const targetLimit = 5

func selectTarget(field, object string, options []TargetOption) *TargetSelection {
	if len(options) == 0 {
		return &TargetSelection{Status: "not_found", Field: field, Prompt: "没找到匹配的" + object + "，请核对站内名称或编号。", Options: []TargetOption{}}
	}
	return &TargetSelection{Status: "needs_selection", Field: field, Prompt: "匹配到多个" + object + "，你指的是哪一个？",
		Options: options[:min(len(options), targetLimit)], More: len(options) > targetLimit}
}

type AccountTarget struct {
	ID          int    `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name,omitempty"`
}

// The shared report requires an exact login. Do not fall back to nicknames,
// case-insensitive collation matches, wildcard searches or a candidate list.
func ResolveUsageUsername(ctx context.Context, name string) (AccountTarget, error) {
	var rows []AccountTarget
	err := DB.WithContext(ctx).Model(&User{}).Select("id", "username").
		Where("username = ?", name).Limit(2).Find(&rows).Error
	if err != nil {
		return AccountTarget{}, err
	}
	if name == "" || len(rows) != 1 || rows[0].Username != name {
		return AccountTarget{}, selectTarget("username", "站内账号", nil)
	}
	return rows[0], nil
}

func ResolveAccountTarget(ctx context.Context, id int, name string) (AccountTarget, error) {
	if id <= 0 && name == "" {
		return AccountTarget{}, ErrSelectUser
	}
	q := DB.WithContext(ctx).Model(&User{}).Select("id", "username", "display_name")
	if id > 0 {
		q = q.Where("id = ?", id)
	}
	if name != "" {
		q = q.Where("(username = ? OR display_name = ?)", name, name)
	}
	var rows []AccountTarget
	if err := q.Order("id").Limit(targetLimit + 1).Find(&rows).Error; err != nil {
		return AccountTarget{}, err
	}
	if len(rows) == 1 {
		return rows[0], nil
	}
	var options []TargetOption
	for _, row := range rows {
		label := row.Username
		// A shared display name adds no distinguishing information. The owner
		// can answer with the exact username shown without transcribing an ID.
		if row.DisplayName != "" && row.DisplayName != label && row.DisplayName != name {
			label += "（" + row.DisplayName + "）"
		}
		options = append(options, TargetOption{ID: row.ID, Label: label})
	}
	return AccountTarget{}, selectTarget("user_id", "账号", options)
}

// Numeric channel IDs also support historical reports for retired channels.
func ResolveChannelTarget(ctx context.Context, id int, name string) (int, error) {
	if name == "" && id > 0 {
		return id, nil
	}
	q := DB.WithContext(ctx).Model(&Channel{}).Select("id", "name").Where("name = ?", name)
	if id > 0 {
		q = q.Where("id = ?", id)
	}
	var rows []Channel
	if err := q.Order("id").Limit(targetLimit + 1).Find(&rows).Error; err != nil {
		return 0, err
	}
	if len(rows) == 1 {
		return rows[0].Id, nil
	}
	var options []TargetOption
	for _, row := range rows {
		options = append(options, TargetOption{ID: row.Id, Label: row.Name})
	}
	return 0, selectTarget("channel_id", "渠道", options)
}

func subscriptionOptions(ctx context.Context, subs []UserSubscription) error {
	ids := make([]int, 0, len(subs))
	for _, sub := range subs {
		ids = append(ids, sub.PlanId)
	}
	var plans []SubscriptionPlan
	if err := DB.WithContext(ctx).Select("id", "title").Where("id IN ?", ids).Find(&plans).Error; err != nil {
		return err
	}
	titles := make(map[int]string, len(plans))
	for _, plan := range plans {
		titles[plan.Id] = plan.Title
	}
	var options []TargetOption
	for _, sub := range subs {
		title := strings.TrimSpace(titles[sub.PlanId])
		if title == "" {
			title = fmt.Sprintf("套餐 #%d", sub.PlanId)
		}
		expires := time.Unix(sub.EndTime, 0).In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02 15:04")
		label := fmt.Sprintf("%s，已用 %d 额度，%s 到期（北京时间）", title, sub.AmountUsed, expires)
		options = append(options, TargetOption{ID: sub.Id, Label: label})
	}
	return selectTarget("subscription_id", "订阅", options)
}
