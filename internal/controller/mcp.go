package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"work-ledger/internal/apperr"
	"work-ledger/internal/service"
	"work-ledger/internal/timeutil"
	"work-ledger/internal/validator"
)

// MCP server（Model Context Protocol，Streamable HTTP 传输，无状态）：POST /mcp 接收 JSON-RPC 2.0 消息。
// 鉴权：Authorization: Bearer <个人访问令牌>（在“账号安全”中生成），agent 以令牌持有人的身份和权限工作。
// 管理员在“系统与 AI”中开启后才可用（默认关闭）。

const mcpLatestProtocol = "2025-06-18"

var mcpProtocols = map[string]bool{"2025-06-18": true, "2025-03-26": true, "2024-11-05": true}

func (c *Controllers) registerMCP(mux interface {
	Handle(string, http.Handler)
}) {
	mux.Handle("POST /mcp", http.HandlerFunc(c.mcpHandle))
	notAllowed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		apiFail(w, http.StatusMethodNotAllowed, "method_not_allowed", "MCP 端点只接受 POST（本服务不提供 SSE 推送流）。")
	})
	mux.Handle("GET /mcp", notAllowed)
	mux.Handle("DELETE /mcp", notAllowed)
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// mcpOriginOK 防 DNS 重绑定：带 Origin 头的请求必须来自本站（APP_URL 或请求的 Host）。
func (c *Controllers) mcpOriginOK(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if app, err := url.Parse(c.S.Core.Cfg.App.URL); err == nil && strings.EqualFold(u.Host, app.Host) {
		return true
	}
	return false
}

func (c *Controllers) mcpHandle(w http.ResponseWriter, r *http.Request) {
	if !c.S.Settings.MCPEnabled() {
		apiFail(w, http.StatusForbidden, "mcp_disabled", "管理员尚未启用 MCP 服务。")
		return
	}
	if !c.mcpOriginOK(r) {
		apiFail(w, http.StatusForbidden, "origin_not_allowed", "不允许的来源。")
		return
	}
	m := bearerRe.FindStringSubmatch(strings.TrimSpace(r.Header.Get("Authorization")))
	var userID int64
	if m != nil {
		var err error
		if userID, err = c.S.Tokens.Authenticate(m[1]); err != nil {
			c.S.Core.Log.Error("mcp auth", "err", err)
			apiFail(w, 500, "server_error", "服务器内部错误")
			return
		}
	}
	if userID == 0 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="work-ledger-mcp"`)
		apiFail(w, http.StatusUnauthorized, "unauthorized", "缺少或无效的个人访问令牌（在“账号安全”中生成）。")
		return
	}
	user, err := c.S.Auth.LoadActiveUser(userID)
	if err != nil || user == nil {
		apiFail(w, http.StatusUnauthorized, "unauthorized", "令牌所属账号不可用。")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		apiFail(w, 400, "bad_request", "读取请求失败。")
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") { // 批量
		var reqs []rpcRequest
		if err := json.Unmarshal(body, &reqs); err != nil {
			mcpWrite(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "JSON 解析失败"}})
			return
		}
		var out []rpcResponse
		for _, q := range reqs {
			if resp, ok := c.mcpDispatch(r.Context(), user, q); ok {
				out = append(out, resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		mcpWrite(w, out)
		return
	}
	var q rpcRequest
	if err := json.Unmarshal(body, &q); err != nil {
		mcpWrite(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "JSON 解析失败"}})
		return
	}
	resp, ok := c.mcpDispatch(r.Context(), user, q)
	if !ok { // 通知或响应：无需回复
		w.WriteHeader(http.StatusAccepted)
		return
	}
	mcpWrite(w, resp)
}

func mcpWrite(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// mcpDispatch 处理一条消息；返回 false 表示不需要回复（通知）。
func (c *Controllers) mcpDispatch(ctx context.Context, user service.Row, q rpcRequest) (rpcResponse, bool) {
	isNotification := len(q.ID) == 0 || string(q.ID) == "null"
	resp := rpcResponse{JSONRPC: "2.0", ID: q.ID}
	if q.JSONRPC != "2.0" || q.Method == "" {
		if isNotification {
			return resp, false
		}
		resp.Error = &rpcError{-32600, "无效的 JSON-RPC 请求"}
		return resp, true
	}
	if isNotification { // notifications/initialized、notifications/cancelled 等
		return resp, false
	}
	switch q.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(q.Params, &p)
		version := mcpLatestProtocol
		if mcpProtocols[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "work-ledger", "title": c.S.Core.Cfg.App.Name, "version": c.Version},
			"instructions": "工作台账系统 MCP 服务。所有工具都以令牌持有人（" + user.Str("name") + "）的身份和权限执行，" +
				"能看到和操作的范围与其在网页上一致。日期格式 YYYY-MM-DD，工作时间格式 YYYY-MM-DDTHH:MM。" +
				"新建台账前可先调用 list_categories 和 list_participants 取得可选的分类与参与人员 id。",
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpToolDefs()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(q.Params, &p); err != nil || p.Name == "" {
			resp.Error = &rpcError{-32602, "缺少工具名称"}
			return resp, true
		}
		tool, ok := c.mcpTools()[p.Name]
		if !ok {
			resp.Error = &rpcError{-32602, "未知工具：" + p.Name}
			return resp, true
		}
		args := validator.Input{}
		if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
			if err := json.Unmarshal(p.Arguments, &args); err != nil {
				resp.Error = &rpcError{-32602, "arguments 必须是 JSON 对象"}
				return resp, true
			}
		}
		resp.Result = c.mcpCall(ctx, user, p.Name, tool, args)
	default:
		resp.Error = &rpcError{-32601, "不支持的方法：" + q.Method}
	}
	return resp, true
}

type mcpToolFunc func(ctx context.Context, user service.Row, args validator.Input) (any, error)

// mcpCall 执行工具：业务错误（权限、参数、数据不存在）以 isError 结果返回给 agent，便于其自行修正。
func (c *Controllers) mcpCall(ctx context.Context, user service.Row, name string, tool mcpToolFunc, args validator.Input) map[string]any {
	out, err := tool(ctx, user, args)
	if err != nil {
		msg := "服务器内部错误"
		if e, ok := apperr.As(err); ok {
			msg = e.Message
			if len(e.Fields) > 0 {
				parts := make([]string, 0, len(e.Fields))
				for k, v := range e.Fields {
					parts = append(parts, k+"："+v)
				}
				msg += "（" + strings.Join(parts, "；") + "）"
			}
		} else {
			c.S.Core.Log.Error("mcp tool error", "tool", name, "user", user.Str("username"), "err", err)
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
	}
	structured, ok := out.(map[string]any)
	if !ok {
		structured = map[string]any{"result": out}
	}
	raw, _ := json.MarshalIndent(structured, "", "  ")
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "structuredContent": structured, "isError": false}
}

// ---------------------------------------------------------------------------
// 工具定义
// ---------------------------------------------------------------------------

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

func enumProp(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

var mcpReportProps = map[string]any{
	"kind":       enumProp("总结类型：weekly 周报、annual 年度总结、period 时段总结", "weekly", "annual", "period"),
	"week_start": prop("string", "weekly：所在周期内的任意日期 YYYY-MM-DD，默认本周期"),
	"year":       prop("integer", "annual：年度，默认今年"),
	"start_date": prop("string", "period：开始日期 YYYY-MM-DD（必填）"),
	"end_date":   prop("string", "period：结束日期 YYYY-MM-DD（必填）"),
	"target":     prop("string", "统计范围，取值见 list_report_targets（如 self、team、dept:3、user:5）；默认为本人有权查看的默认范围"),
}

func withProps(base map[string]any, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

var mcpRecordProps = map[string]any{
	"work_category_id":    prop("integer", "工作分类 id（list_categories）"),
	"project_category_id": prop("integer", "子分类 id；分类勾选了“有子分类”且有启用的子分类时必填"),
	"content":             prop("string", "工作内容，最多 5000 字"),
	"work_at":             prop("string", "工作日期时间 YYYY-MM-DDTHH:MM"),
	"difficulty":          prop("integer", "难易度 1-5（1 很简单）"),
	"work_count":          prop("integer", "工作次数 1-100，默认 1"),
	"participant_ids":     map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "参与人员 id（list_participants）；只能选台账所属部门及下级部门的人"},
}

func mcpToolDefs() []map[string]any {
	ro := map[string]any{"readOnlyHint": true}
	write := map[string]any{"readOnlyHint": false, "destructiveHint": false}
	return []map[string]any{
		{"name": "whoami", "description": "当前令牌持有人的身份、部门和数据权限范围。", "inputSchema": obj(map[string]any{}), "annotations": ro},
		{"name": "list_records", "description": "查询工作台账（按权限范围）。scope：mine 本人创建或参与的（默认）、team 团队（领导）、all 全部（管理员）。",
			"inputSchema": obj(map[string]any{
				"scope":       enumProp("范围", "mine", "team", "all"),
				"from":        prop("string", "开始日期 YYYY-MM-DD"),
				"to":          prop("string", "结束日期 YYYY-MM-DD"),
				"category_id": prop("integer", "工作分类 id"),
				"project_id":  prop("integer", "子分类 id"),
				"employee_id": prop("integer", "记录人 id（team / all）"),
				"q":           prop("string", "关键词（内容、记录人、分类、参与人）"),
				"page":        prop("integer", "页码，默认 1"),
				"page_size":   prop("integer", "每页条数 1-100，默认 20"),
			}), "annotations": ro},
		{"name": "get_record", "description": "查看单条台账详情（含参与人员和当前用户能否编辑/隐藏）。", "inputSchema": obj(map[string]any{"id": prop("integer", "台账 id")}, "id"), "annotations": ro},
		{"name": "list_categories", "description": "列出当前用户填写台账时可选的工作分类及其子分类。", "inputSchema": obj(map[string]any{}), "annotations": ro},
		{"name": "list_participants", "description": "列出当前用户填写台账时可选的参与人员（本部门及下级部门）。", "inputSchema": obj(map[string]any{}), "annotations": ro},
		{"name": "list_report_targets", "description": "列出当前用户可用的总结统计范围（target 取值）。", "inputSchema": obj(map[string]any{}), "annotations": ro},
		{"name": "get_report_data", "description": "取周报 / 年度 / 时段的结构化统计数据和台账明细（隐藏的台账不计入），可供 agent 自行撰写总结。",
			"inputSchema": obj(mcpReportProps, "kind"), "annotations": ro},
		{"name": "list_reports", "description": "列出已保存的历史总结。", "inputSchema": obj(map[string]any{
			"kind": enumProp("总结类型", "weekly", "annual", "period"), "limit": prop("integer", "条数 1-50，默认 10")}, "kind"), "annotations": ro},
		{"name": "get_report", "description": "查看一份已保存的总结全文。", "inputSchema": obj(map[string]any{
			"kind": enumProp("总结类型", "weekly", "annual", "period"), "id": prop("integer", "总结 id")}, "kind", "id"), "annotations": ro},
		{"name": "generate_summary", "description": "用本系统配置的 AI 生成总结并保存到历史记录（使用管理员的写作要求和令牌持有人保存的长期提示词，可附带本次补充要求）。耗时 10 秒到 2 分钟。",
			"inputSchema": obj(withProps(mcpReportProps, map[string]any{
				"style":        enumProp("写作风格", "concise", "normal", "detailed"),
				"instructions": prop("string", "本次补充要求，最多 500 字"),
			}), "kind"), "annotations": write},
		{"name": "save_summary", "description": "把 agent 自己写好的总结（Markdown）保存到历史记录，统计范围与周期参数同 get_report_data。",
			"inputSchema": obj(withProps(mcpReportProps, map[string]any{"content": prop("string", "总结正文（Markdown）")}), "kind", "content"), "annotations": write},
		{"name": "create_record", "description": "以当前用户身份新建一条工作台账（规则与网页一致）。",
			"inputSchema": obj(mcpRecordProps, "work_category_id", "content", "work_at", "difficulty", "participant_ids"), "annotations": write},
		{"name": "update_record", "description": "编辑台账：只需传要修改的字段，未传的保持原值（需要有编辑权限）。",
			"inputSchema": obj(withProps(mcpRecordProps, map[string]any{"id": prop("integer", "台账 id")}), "id"), "annotations": write},
		{"name": "set_record_hidden", "description": "隐藏或恢复台账。隐藏后仍在列表中显示，但不计入总结和统计（需要有隐藏权限）。",
			"inputSchema": obj(map[string]any{"id": prop("integer", "台账 id"), "hidden": prop("boolean", "true 隐藏，false 恢复")}, "id", "hidden"), "annotations": write},
	}
}

func (c *Controllers) mcpTools() map[string]mcpToolFunc {
	return map[string]mcpToolFunc{
		"whoami":              c.mcpWhoami,
		"list_records":        c.mcpListRecords,
		"get_record":          c.mcpGetRecord,
		"list_categories":     c.mcpListCategories,
		"list_participants":   c.mcpListParticipants,
		"list_report_targets": c.mcpReportTargets,
		"get_report_data":     c.mcpReportData,
		"list_reports":        c.mcpListReports,
		"get_report":          c.mcpGetReport,
		"generate_summary":    c.mcpGenerate,
		"save_summary":        c.mcpSaveSummary,
		"create_record":       c.mcpCreateRecord,
		"update_record":       c.mcpUpdateRecord,
		"set_record_hidden":   c.mcpSetHidden,
	}
}

// ---------------------------------------------------------------------------
// 工具实现（全部调用 service，按令牌持有人的权限执行）
// ---------------------------------------------------------------------------

func (c *Controllers) mcpWhoami(_ context.Context, user service.Row, _ validator.Input) (any, error) {
	sc, err := c.S.Core.ScopeFor(user)
	if err != nil {
		return nil, err
	}
	scope := "本人创建或参与的台账"
	switch {
	case sc.All:
		scope = "全部台账（系统管理员）"
	case sc.IsTeamScope():
		scope = "本人及团队（下属 / 分管部门）的台账"
	}
	return map[string]any{
		"id": user.Int("id"), "name": user.Str("name"), "username": user.Str("username"), "role": user.Str("role"),
		"position": user.Str("position_name"), "department": user.Str("department_path"), "data_scope": scope,
		"is_leader": sc.IsTeamScope(), "is_admin": sc.All, "subordinate_count": len(sc.UserIDs),
	}, nil
}

func mcpRecord(r service.Row) map[string]any {
	out := map[string]any{
		"id": r.Int("id"), "work_at": timeutil.FormatDateTime(r.Str("work_at")), "category": r.Str("category_name"),
		"category_id": r.Int("work_category_id"), "subcategory": r.Str("project_name"), "content": r.Str("content"),
		"difficulty": r.Int("difficulty"), "work_count": r.Int("work_count"), "creator": r.Str("creator_name"),
		"creator_id": r.Int("created_by"), "department": r.Str("department_path"), "participants": r.Str("participants_text"),
		"hidden": r.Bool("is_hidden"), "updated_at": timeutil.FormatDateTime(r.Str("updated_at")), "last_editor": r.Str("editor_name"),
	}
	if r.Int("project_category_id") > 0 {
		out["subcategory_id"] = r.Int("project_category_id")
	}
	return out
}

func (c *Controllers) mcpListRecords(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPRecordList(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.MCPRecordListInput)
	sc, err := c.S.Core.ScopeFor(user)
	if err != nil {
		return nil, err
	}
	fi := p.Filter
	f := service.RecordFilter{From: fi.From, To: fi.To, CategoryID: fi.CategoryID, ProjectID: fi.ProjectID, Q: fi.Q}
	switch p.Scope {
	case "team":
		if !sc.All && !sc.IsTeamScope() {
			return nil, apperr.Forbidden("你目前没有下属，也没有分管部门，无法查看团队台账。")
		}
		f.EmployeeID = fi.EmployeeID
	case "all":
		if !sc.All {
			return nil, apperr.Forbidden("只有系统管理员可以查看全部台账，请改用 scope=mine 或 team。")
		}
		f.EmployeeID, f.DepartmentID = fi.EmployeeID, fi.DepartmentID
	default:
		f.InvolvedIDs = []int64{user.Int("id")}
	}
	res, err := c.S.Records.List(sc, f, fi.Page, p.PageSize)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(res.Items))
	for _, r := range res.Items {
		items = append(items, mcpRecord(r))
	}
	return map[string]any{"total": res.Total, "page": res.Page, "page_size": res.PerPage, "records": items}, nil
}

func (c *Controllers) mcpGetRecord(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.ID(args)
	if err != nil {
		return nil, err
	}
	sc, err := c.S.Core.ScopeFor(user)
	if err != nil {
		return nil, err
	}
	rec, err := c.S.Records.Find(sc, in.(validator.IDInput).ID)
	if err != nil {
		return nil, err
	}
	out := mcpRecord(rec)
	var parts []map[string]any
	if ps, ok := rec["participants"].([]service.Row); ok {
		for _, p := range ps {
			parts = append(parts, map[string]any{"id": p.Int("id"), "name": p.Str("name")})
		}
	}
	out["participants"] = parts
	out["created_at"] = timeutil.FormatDateTime(rec.Str("created_at"))
	out["can_edit"] = c.S.Records.CanEditRecord(sc, rec, user)
	out["can_hide"] = c.S.Records.CanHideRecord(sc, rec, user)
	if rec.Bool("is_hidden") {
		out["hidden_by"], out["hidden_at"] = rec.Str("hidden_by_name"), timeutil.FormatDateTime(rec.Str("hidden_at"))
	}
	return out, nil
}

func (c *Controllers) mcpListCategories(_ context.Context, user service.Row, _ validator.Input) (any, error) {
	cats, projects, err := c.S.Categories.UsableFor(user.Int("department_id"), 0, 0)
	if err != nil {
		return nil, err
	}
	subs := map[int64][]map[string]any{}
	for _, p := range projects {
		subs[p.Int("work_category_id")] = append(subs[p.Int("work_category_id")], map[string]any{"id": p.Int("id"), "name": p.Str("name")})
	}
	out := make([]map[string]any, 0, len(cats))
	for _, cat := range cats {
		item := map[string]any{"id": cat.Int("id"), "name": cat.Str("label"), "has_subcategories": cat.Bool("is_customer_project")}
		if s := subs[cat.Int("id")]; len(s) > 0 {
			item["subcategories"] = s
			item["subcategory_required"] = true
		}
		out = append(out, item)
	}
	return map[string]any{"categories": out}, nil
}

func (c *Controllers) mcpListParticipants(_ context.Context, user service.Row, _ validator.Input) (any, error) {
	people, err := c.S.Users.ParticipantOptionsFor(user.Int("department_id"), []int64{user.Int("id")})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(people))
	for _, p := range people {
		if !p.Bool("is_active") {
			continue
		}
		out = append(out, map[string]any{"id": p.Int("id"), "name": p.Str("name"), "employee_no": p.Str("employee_no"), "department": p.Str("department_name")})
	}
	return map[string]any{"participants": out}, nil
}

func (c *Controllers) mcpReportTargets(_ context.Context, user service.Row, _ validator.Input) (any, error) {
	groups, err := c.S.Core.ReportTargetOptions(user)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, g := range groups {
		for _, o := range g.Options {
			out = append(out, map[string]any{"target": o.Value, "label": o.Label, "group": g.Label})
		}
	}
	if len(out) == 0 {
		out = append(out, map[string]any{"target": "", "label": "本人", "group": "个人"})
	}
	return map[string]any{"targets": out}, nil
}

// mcpReportOf 按 kind 取统计数据（统计范围经 ResolveTarget 按权限校验）。
func (c *Controllers) mcpReportOf(user service.Row, p validator.MCPReportInput) (*service.ReportData, error) {
	t, err := c.S.Core.ResolveTarget(user, p.Target, 0)
	if err != nil {
		return nil, err
	}
	max := c.S.Core.Cfg.Limits.MaxRecordsForAPI
	switch p.Kind {
	case "annual":
		year := p.Year
		if year == 0 {
			year = timeutil.Year()
		}
		return c.S.Annual.Data(year, t, true, max)
	case "period":
		return c.S.Period.Data(p.StartDate, p.EndDate, t, true, max)
	}
	start := c.S.Settings.DefaultWeekStart()
	if p.WeekStart != "" {
		start = c.S.Settings.StartOfCycleFor(p.WeekStart)
	}
	return c.S.Weekly.Data(start, service.WeekEndFor(start), t, true, max)
}

func (c *Controllers) mcpReportData(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPReport(args)
	if err != nil {
		return nil, err
	}
	d, err := c.mcpReportOf(user, in.(validator.MCPReportInput))
	if err != nil {
		return nil, err
	}
	return map[string]any{"data": d}, nil
}

func (c *Controllers) mcpSaveReport(p validator.MCPReportInput, d *service.ReportData, content, source string, userID int64) (int64, error) {
	switch p.Kind {
	case "annual":
		return c.S.Annual.Save(d, content, source, userID)
	case "period":
		return c.S.Period.Save(d, content, source, userID)
	}
	return c.S.Weekly.Save(d, content, source, userID)
}

func (c *Controllers) mcpGenerate(ctx context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPReport(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.MCPReportInput)
	if err := c.aiReady(false); err != nil {
		return nil, err
	}
	d, err := c.mcpReportOf(user, p)
	if err != nil {
		return nil, err
	}
	kind, _ := service.PromptKindByKey(p.Kind)
	personal, err := c.S.Core.UserPrompt(user.Int("id"), kind) // 令牌持有人保存的长期提示词
	if err != nil {
		return nil, err
	}
	var content string
	switch p.Kind {
	case "annual":
		content, err = c.S.Annual.Generate(ctx, d, p.Style, personal, p.Instructions)
	case "period":
		content, err = c.S.Period.Generate(ctx, d, p.Style, personal, p.Instructions)
	default:
		content, err = c.S.Weekly.Generate(ctx, d, p.Style, personal, p.Instructions)
	}
	if err != nil {
		c.S.Core.Log.Error("MCP 总结生成失败", "kind", p.Kind, "user", user.Str("username"), "err", err)
		return nil, aiFailed("总结", err)
	}
	id, err := c.mcpSaveReport(p, d, content, "ai", user.Int("id"))
	if err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp summary generated", "kind", p.Kind, "report_id", id, "user", user.Str("username"))
	return map[string]any{"report_id": id, "kind": p.Kind, "scope": d.Scope.Label, "model": c.S.AI.Model(), "content": content}, nil
}

func (c *Controllers) mcpSaveSummary(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPSummarySave(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.MCPReportInput)
	d, err := c.mcpReportOf(user, p)
	if err != nil {
		return nil, err
	}
	id, err := c.mcpSaveReport(p, d, p.Content, "api", user.Int("id"))
	if err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp summary saved", "kind", p.Kind, "report_id", id, "user", user.Str("username"))
	return map[string]any{"report_id": id, "kind": p.Kind, "scope": d.Scope.Label}, nil
}

func (c *Controllers) mcpListReports(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPReportRef(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.MCPReportRefInput)
	var rows []service.Row
	switch p.Kind {
	case "annual":
		rows, err = c.S.Annual.History(user, p.Limit)
	case "period":
		rows, err = c.S.Period.History(user, p.Limit)
	default:
		rows, err = c.S.Weekly.History(user, p.Limit)
	}
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{"id": r.Int("id"), "scope": r.Str("scope_label"), "source": r.Str("source"), "created_at": timeutil.FormatDateTime(r.Str("created_at"))}
		for _, k := range []string{"week_start", "week_end", "report_year", "start_date", "end_date", "period_label"} {
			if v, ok := r[k]; ok && v != nil {
				item[k] = v
			}
		}
		out = append(out, item)
	}
	return map[string]any{"reports": out}, nil
}

func (c *Controllers) mcpGetReport(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.MCPReportRef(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.MCPReportRefInput)
	if p.ID <= 0 {
		return nil, apperr.Validation(map[string]string{"id": "请提供总结 id。"})
	}
	var r service.Row
	switch p.Kind {
	case "annual":
		r, err = c.S.Annual.Find(user, p.ID)
	case "period":
		r, err = c.S.Period.Find(user, p.ID)
	default:
		r, err = c.S.Weekly.Find(user, p.ID)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, k := range []string{"id", "scope_label", "content", "source", "model", "week_start", "week_end", "report_year", "start_date", "end_date", "period_label"} {
		if v, ok := r[k]; ok && v != nil {
			out[k] = v
		}
	}
	out["created_at"] = timeutil.FormatDateTime(r.Str("created_at"))
	return out, nil
}

// mcpNormalizeWorkAt 允许 work_at 写成 “YYYY-MM-DD HH:MM[:SS]”，转为网页表单的 YYYY-MM-DDTHH:MM。
func mcpNormalizeWorkAt(args validator.Input) {
	s, ok := args["work_at"].(string)
	if !ok {
		return
	}
	s = strings.Replace(strings.TrimSpace(s), " ", "T", 1)
	if len(s) > 16 && s[10] == 'T' {
		s = s[:16]
	}
	args["work_at"] = s
}

func (c *Controllers) mcpCreateRecord(_ context.Context, user service.Row, args validator.Input) (any, error) {
	mcpNormalizeWorkAt(args)
	if _, ok := args["work_count"]; !ok {
		args["work_count"] = 1
	}
	in, err := validator.RecordCreate(args)
	if err != nil {
		return nil, err
	}
	id, err := c.S.Records.Create(user, toRecordInput(in.(validator.RecordInput)))
	if err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp record created", "record_id", id, "user", user.Str("username"))
	return map[string]any{"id": id, "message": "工作记录已保存。"}, nil
}

func (c *Controllers) mcpUpdateRecord(_ context.Context, user service.Row, args validator.Input) (any, error) {
	ref, err := validator.ID(args)
	if err != nil {
		return nil, err
	}
	id := ref.(validator.IDInput).ID
	sc, err := c.S.Core.ScopeFor(user)
	if err != nil {
		return nil, err
	}
	rec, err := c.S.Records.Find(sc, id)
	if err != nil {
		return nil, err
	}
	// 未传的字段沿用原值
	merged := validator.Input{
		"id": id, "work_category_id": rec.Int("work_category_id"), "project_category_id": rec.Int("project_category_id"),
		"content": rec.Str("content"), "work_at": timeutil.ToLocalInput(rec.Str("work_at")),
		"difficulty": rec.Int("difficulty"), "work_count": rec.Int("work_count"),
	}
	var parts []any
	if ps, ok := rec["participants"].([]service.Row); ok {
		for _, p := range ps {
			parts = append(parts, p.Int("id"))
		}
	}
	merged["participant_ids"] = parts
	for k, v := range args {
		merged[k] = v
	}
	mcpNormalizeWorkAt(merged)
	in, err := validator.RecordUpdate(merged)
	if err != nil {
		return nil, err
	}
	if err := c.S.Records.Update(sc, user, id, toRecordInput(in.(validator.RecordInput))); err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp record updated", "record_id", id, "user", user.Str("username"))
	return map[string]any{"id": id, "message": "工作记录已更新。"}, nil
}

func (c *Controllers) mcpSetHidden(_ context.Context, user service.Row, args validator.Input) (any, error) {
	in, err := validator.RecordHide(args)
	if err != nil {
		return nil, err
	}
	p := in.(validator.HideInput)
	sc, err := c.S.Core.ScopeFor(user)
	if err != nil {
		return nil, err
	}
	if _, err := c.S.Records.SetHidden(sc, user, p.ID, p.Hidden); err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp record hidden", "record_id", p.ID, "hidden", p.Hidden, "user", user.Str("username"))
	return map[string]any{"id": p.ID, "hidden": p.Hidden}, nil
}
