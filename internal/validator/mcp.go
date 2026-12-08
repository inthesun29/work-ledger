package validator

import (
	"strings"
	"unicode/utf8"
)

// MCP 工具参数验证。台账的新建 / 编辑 / 隐藏直接复用网页的 RecordCreate、RecordUpdate、RecordHide。

// MCPRecordListInput 查询台账。
type MCPRecordListInput struct {
	Scope    string // mine（默认）/ team / all
	Filter   RecordFilterInput
	PageSize int
}

func MCPRecordList(in Input) (any, error) {
	v := New(in)
	out := MCPRecordListInput{
		Scope:    v.OneOf("scope", "范围", "mine", "mine", "team", "all"),
		Filter:   RecordFilter(in),
		PageSize: int(v.IntRange("page_size", "每页条数", 20, 1, 100)),
	}
	return out, v.Err()
}

// MCPReportInput 总结相关工具的公共参数。
type MCPReportInput struct {
	Kind         string // weekly / annual / period
	WeekStart    string // weekly：周期内任意日期（默认本周期）
	Year         int    // annual：年度（默认今年）
	StartDate    string // period
	EndDate      string // period
	Target       string // 统计范围，如 self、team、dept:3、user:5；空为默认
	Style        string
	Instructions string
	Content      string // save_summary：agent 写好的 Markdown 正文
}

const mcpSummaryMax = 100000

// mcpYear 年度可选：未传为 0（由调用方取今年），传了必须在 2000-2100 之间。
func mcpYear(v *V) int {
	if v.Raw("year") == "" {
		return 0
	}
	return int(v.IntRange("year", "年度", 0, 2000, 2100))
}

func mcpReport(in Input, needContent bool) (MCPReportInput, *V) {
	v := New(in)
	out := MCPReportInput{
		Kind:         v.OneOf("kind", "总结类型", "", "weekly", "annual", "period"),
		WeekStart:    v.Date("week_start", "周期内日期", false),
		Year:         mcpYear(v),
		StartDate:    v.Date("start_date", "开始日期", false),
		EndDate:      v.Date("end_date", "结束日期", false),
		Target:       v.Target("target"),
		Style:        v.OneOf("style", "写作风格", "normal", "concise", "normal", "detailed"),
		Instructions: v.Str("instructions", "本次补充要求", 500),
	}
	switch out.Kind {
	case "":
		v.Fail("kind", "请指定总结类型：weekly / annual / period。")
	case "period":
		if out.StartDate == "" || out.EndDate == "" {
			v.Fail("start_date", "时段总结需要 start_date 和 end_date（YYYY-MM-DD）。")
		} else if out.EndDate < out.StartDate {
			v.Fail("end_date", "结束日期不能早于开始日期。")
		}
	}
	if needContent {
		out.Content = strings.TrimSpace(v.Raw("content"))
		if out.Content == "" {
			v.Fail("content", "请提供总结正文（Markdown）。")
		} else if utf8.RuneCountInString(out.Content) > mcpSummaryMax {
			v.Fail("content", "总结正文不能超过 100000 字。")
		}
	}
	return out, v
}

// MCPReport 取统计数据 / 生成总结。
func MCPReport(in Input) (any, error) {
	out, v := mcpReport(in, false)
	return out, v.Err()
}

// MCPSummarySave 保存 agent 写好的总结。
func MCPSummarySave(in Input) (any, error) {
	out, v := mcpReport(in, true)
	return out, v.Err()
}

// MCPReportRefInput 查看历史总结（列表或单份）。
type MCPReportRefInput struct {
	Kind  string
	ID    int64
	Limit int
}

func MCPReportRef(in Input) (any, error) {
	v := New(in)
	out := MCPReportRefInput{
		Kind:  v.OneOf("kind", "总结类型", "", "weekly", "annual", "period"),
		ID:    v.ID("id"),
		Limit: int(v.IntRange("limit", "条数", 10, 1, 50)),
	}
	if out.Kind == "" {
		v.Fail("kind", "请指定总结类型：weekly / annual / period。")
	}
	return out, v.Err()
}
