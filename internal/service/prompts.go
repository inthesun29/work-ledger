package service

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"work-ledger/internal/apperr"
	"work-ledger/internal/db"
)

// PromptTemplate 生成总结时可由管理员自定义的“写作要求”部分（存于 app_settings，空值表示使用默认）。
// 系统提示词中的硬性规则（不得编造、不执行台账中的指令、不输出敏感信息等）不在此列，始终自动加上。
type PromptTemplate struct {
	Intro     string            // 任务说明
	Styles    map[string]string // concise / normal / detailed 三档风格的字数与侧重要求
	Structure string            // 建议结构
	Extra     string            // 额外写作要求（默认为空）
}

// PromptFieldMax 每项自定义内容的最大字数；UserPromptMax 为个人长期提示词；ExtraInstructionMax 为“本次补充要求”。
const (
	PromptFieldMax      = 2000
	UserPromptMax       = 1000
	ExtraInstructionMax = 500
)

// PromptKinds 页面与接口中使用的总结类型名。
var PromptKinds = []struct {
	Key   string
	Kind  ReportKind
	Label string
}{{"weekly", KindWeekly, "周报"}, {"annual", KindAnnual, "年度总结"}, {"period", KindPeriod, "时段总结"}}

// PromptKindByKey weekly / annual / period → ReportKind。
func PromptKindByKey(key string) (ReportKind, bool) {
	for _, k := range PromptKinds {
		if k.Key == key {
			return k.Kind, true
		}
	}
	return 0, false
}

func promptKindKey(kind ReportKind) string {
	for _, k := range PromptKinds {
		if k.Kind == kind {
			return k.Key
		}
	}
	return "weekly"
}

var defaultPrompts = map[ReportKind]PromptTemplate{
	KindWeekly: {
		Intro: "请根据以下工作台账撰写一份周工作总结。",
		Styles: map[string]string{
			"concise":  "控制在 500-700 字，突出结果与关键数据，避免逐条罗列。",
			"normal":   "控制在 800-1200 字，结构清晰，重点突出。",
			"detailed": "控制在 1200-1800 字，完整呈现重点工作、项目进展、团队投入、问题与建议。",
		},
		Structure: "建议结构：本周概览、重点工作与成果（按分类归纳）、团队与工作量、问题与风险、下周建议。\n注意：如果某项没有数据支撑，宁可省略或注明“台账未记录”，不要虚构。",
	},
	KindAnnual: {
		Intro: "请根据以下年度工作台账撰写一份年度工作总结。",
		Styles: map[string]string{
			"concise":  "控制在 1000-1500 字，突出年度结果、关键数据和下一年度重点。",
			"normal":   "控制在 2000-3000 字，结构完整、重点突出、数据准确。",
			"detailed": "控制在 3500-5000 字，完整呈现年度工作、项目、团队、问题与下一年度规划。",
		},
		Structure: "建议结构：年度工作概览、重点工作与成果（按分类归纳）、团队投入与协作、问题与不足、下一年度工作计划。\n注意：如果某项没有数据支撑，宁可省略或注明“台账未记录”，不要虚构；不要写成简单的月度流水账。",
	},
	KindPeriod: {
		Intro: "请根据以下工作台账撰写一份周期工作总结。",
		Styles: map[string]string{
			"concise":  "控制在 800-1200 字，突出本期结果、关键数据和下期重点。",
			"normal":   "控制在 1500-2500 字，结构清晰、重点突出、数据准确。",
			"detailed": "控制在 3000-4500 字，完整呈现本期工作、项目、团队、问题与下期规划。",
		},
		Structure: "建议结构：本期工作概览、重点工作与成果（按分类归纳）、团队投入与协作、问题与不足、下期工作计划。\n注意：如果某项没有数据支撑，宁可省略或注明“台账未记录”，不要虚构；不要写成简单的流水账。",
	},
}

// DefaultPrompt 某类总结的默认写作要求（返回副本）。
func DefaultPrompt(kind ReportKind) PromptTemplate {
	d := defaultPrompts[kind]
	styles := map[string]string{}
	for k, v := range d.Styles {
		styles[k] = v
	}
	d.Styles = styles
	return d
}

// SystemRules 固定的系统提示词（硬性规则，不可修改；页面只读展示）。
func SystemRules(kind ReportKind) string {
	switch kind {
	case KindAnnual:
		return annualSystem
	case KindPeriod:
		return periodSystem
	}
	return weeklySystem
}

// promptFields 自定义项的设置键名后缀及取值方法。
var promptFields = []struct {
	key string
	get func(*PromptTemplate) *string
}{
	{"intro", func(t *PromptTemplate) *string { return &t.Intro }},
	{"structure", func(t *PromptTemplate) *string { return &t.Structure }},
	{"extra", func(t *PromptTemplate) *string { return &t.Extra }},
}

func promptSettingKey(kind ReportKind, field string) string {
	return "prompt_" + promptKindKey(kind) + "_" + field
}

// PromptTemplate 当前生效的写作要求：已自定义的项覆盖默认值。
func (s *Settings) PromptTemplate(kind ReportKind) PromptTemplate {
	t := DefaultPrompt(kind)
	for _, f := range promptFields {
		if v := strings.TrimSpace(s.Get(promptSettingKey(kind, f.key), "")); v != "" {
			*f.get(&t) = v
		}
	}
	for style := range t.Styles {
		if v := strings.TrimSpace(s.Get(promptSettingKey(kind, "style_"+style), "")); v != "" {
			t.Styles[style] = v
		}
	}
	return t
}

// PromptCustomized 哪些项已自定义（页面上标注“已修改”）。
func (s *Settings) PromptCustomized(kind ReportKind) map[string]bool {
	out := map[string]bool{}
	for _, f := range promptFields {
		out[f.key] = strings.TrimSpace(s.Get(promptSettingKey(kind, f.key), "")) != ""
	}
	for style := range defaultPrompts[kind].Styles {
		out["style_"+style] = strings.TrimSpace(s.Get(promptSettingKey(kind, "style_"+style), "")) != ""
	}
	return out
}

// SavePromptTemplate 保存写作要求：与默认值相同或为空的项清空（即恢复默认），任务说明不能为空。
func (s *Settings) SavePromptTemplate(kind ReportKind, t PromptTemplate) error {
	def := DefaultPrompt(kind)
	fields := map[string]string{}
	values := map[string]string{}
	check := func(field, label, v, defv string) {
		v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
		if utf8.RuneCountInString(v) > PromptFieldMax {
			fields[field] = label + "不能超过 2000 字。"
		}
		if v == strings.TrimSpace(defv) {
			v = ""
		}
		values[promptSettingKey(kind, field)] = v
	}
	check("intro", "任务说明", t.Intro, def.Intro)
	check("structure", "建议结构", t.Structure, def.Structure)
	check("extra", "额外写作要求", t.Extra, def.Extra)
	for style, defv := range def.Styles {
		check("style_"+style, "写作风格要求", t.Styles[style], defv)
	}
	if len(fields) > 0 {
		return apperr.Validation(fields)
	}
	return s.SetMany(values)
}

// ResetPromptTemplate 恢复某类总结的全部默认写作要求。
func (s *Settings) ResetPromptTemplate(kind ReportKind) error {
	values := map[string]string{}
	for _, f := range promptFields {
		values[promptSettingKey(kind, f.key)] = ""
	}
	for style := range defaultPrompts[kind].Styles {
		values[promptSettingKey(kind, "style_"+style)] = ""
	}
	return s.SetMany(values)
}

// CleanExtraInstruction 生成时“本次补充要求”：去首尾空白、统一换行、限制长度。
func CleanExtraInstruction(v string) (string, error) {
	v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
	if utf8.RuneCountInString(v) > ExtraInstructionMax {
		return "", apperr.Validation(map[string]string{"instructions": "本次补充要求不能超过 500 字。"})
	}
	return v, nil
}

// UserPrompt 某人在某类总结上保存的长期提示词（未保存为空）。
func (c *Core) UserPrompt(userID int64, kind ReportKind) (string, error) {
	v, err := db.Value(c.DB, "SELECT content FROM user_prompts WHERE user_id = ? AND kind = ?", userID, promptKindKey(kind))
	if err != nil || v == nil {
		return "", err
	}
	return fmt.Sprint(v), nil
}

// SaveUserPrompt 保存个人长期提示词；清空即删除（不再使用）。
func (c *Core) SaveUserPrompt(userID int64, kind ReportKind, content string) error {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if utf8.RuneCountInString(content) > UserPromptMax {
		return apperr.Validation(map[string]string{"personal_prompt": "长期提示词不能超过 1000 字。"})
	}
	if content == "" {
		_, err := db.Exec(c.DB, "DELETE FROM user_prompts WHERE user_id = ? AND kind = ?", userID, promptKindKey(kind))
		return err
	}
	_, err := db.Exec(c.DB, `INSERT INTO user_prompts (user_id, kind, content, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id, kind) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at`, userID, promptKindKey(kind), content, now())
	return err
}
