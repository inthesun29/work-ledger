package server

import (
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"work-ledger/internal/config"
	"work-ledger/internal/dbtest"
	"work-ledger/internal/service"
)

type client struct {
	t    *testing.T
	base string
	http *http.Client
	csrf string
}

var csrfRe = regexp.MustCompile(`name="csrf-token" content="([0-9a-f]+)"`)

func (c *client) get(path string) (int, string) {
	resp, err := c.http.Get(c.base + path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if m := csrfRe.FindStringSubmatch(string(b)); m != nil {
		c.csrf = m[1]
	}
	return resp.StatusCode, string(b)
}

func (c *client) post(path, ctype, body string, withCSRF bool) (int, string) {
	req, _ := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	if withCSRF {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func setup(t *testing.T, opts ...func(*config.Config)) (*httptest.Server, string) {
	home := t.TempDir()
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AI.APIToken = "tok"
	for _, o := range opts {
		o(cfg)
	}
	dbtest.Apply(cfg, dbtest.Options(t, home))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d, s, err := Bootstrap(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	res, err := service.Install(s.Core, service.InstallOptions{AdminPassword: "Admin12345", Demo: true})
	if err != nil {
		t.Fatal(err)
	}
	h, err := Handler(cfg, s, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, res.DemoPassword
}

func newClient(t *testing.T, base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: t, base: base, http: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func TestAjaxConventions(t *testing.T) {
	srv, _ := setup(t)
	c := newClient(t, srv.URL)
	if code, _ := c.get("/login"); code != 200 || c.csrf == "" {
		t.Fatalf("login page %d", code)
	}
	if code, _ := c.post("/auth/ajax", "application/json", `{"action":"login","username":"admin","password":"Admin12345"}`, false); code != 419 {
		t.Fatalf("missing CSRF should be 419, got %d", code)
	}
	if code, _ := c.post("/auth/ajax", "application/x-www-form-urlencoded", "action=login", true); code != 415 {
		t.Fatalf("non-JSON should be 415, got %d", code)
	}
	if code, body := c.post("/auth/ajax", "application/json", `{"username":"admin"}`, true); code != 400 || !strings.Contains(body, "action") {
		t.Fatalf("missing action: %d %s", code, body)
	}
	if code, body := c.post("/auth/ajax", "application/json", `{"action":"login","username":"","password":""}`, true); code != 422 || !strings.Contains(body, `"errors"`) {
		t.Fatalf("validator: %d %s", code, body)
	}
	if code, body := c.post("/auth/ajax", "application/json", `{"action":"login","username":"admin","password":"Admin12345"}`, true); code != 200 || !strings.Contains(body, `"redirect":"/"`) {
		t.Fatalf("login: %d %s", code, body)
	}
	for _, p := range []string{"/", "/records", "/my-records", "/records/create", "/people", "/departments", "/categories", "/reports/weekly", "/reports/yearly", "/reports/period", "/settings", "/backup", "/records/import", "/security", "/password", "/org-chart", "/team-records", "/people/3/edit", "/positions", "/departments/create"} {
		if code, body := c.get(p); code != 200 {
			t.Errorf("GET %s = %d %.200s", p, code, body)
		}
	}
	if code, body := c.post("/people/ajax", "application/json", `{"action":"nope"}`, true); code != 400 || !strings.Contains(body, "不支持的操作") {
		t.Fatalf("unknown action: %d %s", code, body)
	}
}

func TestPermissionsAndAPI(t *testing.T) {
	srv, demo := setup(t)
	c := newClient(t, srv.URL)
	c.get("/login")
	c.post("/auth/ajax", "application/json", `{"action":"login","username":"wangwu","password":"`+demo+`"}`, true)
	c.get("/")
	for p, want := range map[string]int{"/records": 403, "/people": 403, "/backup": 403, "/team-records": 403, "/org-chart": 403, "/positions": 403, "/my-records": 200} {
		if code, _ := c.get(p); code != want {
			t.Errorf("employee GET %s = %d, want %d", p, code, want)
		}
	}
	if code, _ := c.post("/people/ajax", "application/json", `{"action":"reset_totp","id":1}`, true); code != 403 {
		t.Errorf("employee ajax admin = %d", code)
	}
	resp, _ := http.Get(srv.URL + "/api/v1/weekly")
	if resp.StatusCode != 401 {
		t.Errorf("api without token = %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/weekly?week_start=2026-01-05", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, _ = http.DefaultClient.Do(req)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"week_start":"2026-01-05"`) {
		t.Errorf("api weekly = %d %.200s", resp.StatusCode, body)
	}
	resp, _ = http.Get(srv.URL + "/assets/libs/tabler/css/tabler.min.css")
	if resp.StatusCode != 200 {
		t.Errorf("static asset = %d", resp.StatusCode)
	}
}

func login(t *testing.T, srv *httptest.Server, user, pass string) *client {
	c := newClient(t, srv.URL)
	c.get("/login")
	if code, body := c.post("/auth/ajax", "application/json", `{"action":"login","username":"`+user+`","password":"`+pass+`"}`, true); code != 200 {
		t.Fatalf("login %s: %d %s", user, code, body)
	}
	c.get("/")
	return c
}

var hrefRe = regexp.MustCompile(`href="(/(?:records|reports/weekly)/export\?[^"]+)"`)

// exportLinks 从页面中取出导出链接（已反转义 HTML）。
func exportLinks(body string) []string {
	var out []string
	for _, m := range hrefRe.FindAllStringSubmatch(body, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	return out
}

// 回归：导出链接必须带上当前筛选条件（曾因模板转义 = 和 & 导致导出全部记录）。
func TestExportHonorsFilters(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	_, all := c.get("/records/export?format=csv&mode=all")
	if n := strings.Count(all, "\n"); n != 7 { // 表头 + 6 条演示台账
		t.Fatalf("unfiltered export lines = %d", n)
	}
	code, page := c.get("/records?from=2000-01-01&to=2000-01-31&q=" + "巡检")
	if code != 200 {
		t.Fatal(code)
	}
	links := exportLinks(page)
	if len(links) != 3 {
		t.Fatalf("export links = %v", links)
	}
	for _, l := range links {
		if !strings.Contains(l, "from=2000-01-01") || !strings.Contains(l, "to=2000-01-31") || !strings.Contains(l, "mode=all") || strings.Contains(l, "%3D") {
			t.Fatalf("export link lost filters: %s", l)
		}
	}
	_, filtered := c.get(links[0])
	if n := strings.Count(filtered, "\n"); n != 1 {
		t.Fatalf("filtered export should be header only, got %d lines", n)
	}
	if !strings.Contains(filtered, "子分类") {
		t.Fatal("export header should use 子分类")
	}
}

func TestWeeklyExportAndTeamPages(t *testing.T) {
	srv, demo := setup(t)
	admin := login(t, srv, "admin", "Admin12345")
	_, page := admin.get("/reports/weekly?week_start=2000-01-05")
	links := exportLinks(page)
	if len(links) != 2 {
		t.Fatalf("weekly export links = %v", links)
	}
	resp, err := admin.http.Get(srv.URL + links[0])
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "spreadsheet") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), "weekly-records-") {
		t.Fatalf("weekly xlsx = %d %s %s", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
	}
	_, csv := admin.get(links[1])
	if n := strings.Count(csv, "\n"); n != 1 {
		t.Fatalf("weekly csv for empty week = %d lines", n)
	}
	// 员工不能越权导出他人范围
	emp := login(t, srv, "wangwu", demo)
	if code, _ := emp.get("/reports/weekly/export?format=csv&week_start=2026-01-05&target=dept:1"); code != 403 {
		t.Fatalf("employee export dept = %d", code)
	}
	if code, _ := emp.get("/reports/weekly/export?format=pdf&week_start=2026-01-05"); code != 422 && code != 400 {
		t.Fatalf("bad format = %d", code)
	}
	// 部门经理：团队台账可访问；旧地址跳转
	mgr := login(t, srv, "manager", demo)
	if code, _ := mgr.get("/team-records"); code != 200 {
		t.Fatalf("manager team records = %d", code)
	}
	if code, _ := mgr.get("/department-records"); code != 302 {
		t.Fatalf("legacy department-records = %d", code)
	}
}

func TestClearDataAjax(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	c.get("/backup")
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"clear","password":"Admin12345","confirm_text":"清空"}`, true); code != 422 || !strings.Contains(body, "confirm_text") {
		t.Fatalf("confirm text: %d %s", code, body)
	}
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"clear","password":"bad","confirm_text":"确认清空","clear_categories":true,"clear_reports":true}`, true); code != 422 || !strings.Contains(body, "password") {
		t.Fatalf("bad password: %d %s", code, body)
	}
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"clear","password":"Admin12345","confirm_text":"确认清空","clear_categories":false,"clear_reports":true}`, true); code != 200 || !strings.Contains(body, "pre-clear-") {
		t.Fatalf("clear: %d %s", code, body)
	}
	_, all := c.get("/records/export?format=csv&mode=all")
	if n := strings.Count(all, "\n"); n != 1 {
		t.Fatalf("records after clear = %d lines", n)
	}
}

func TestParticipantListAndDeleteAjax(t *testing.T) {
	srv, demo := setup(t)
	emp := login(t, srv, "wangwu", demo)
	_, page := emp.get("/my-records")
	if !strings.Contains(page, ">参与</span>") || !strings.Contains(page, "共 3 条记录") {
		t.Fatalf("my records should include participated records with badge")
	}
	// 参与记录：详情可看、无编辑/删除按钮，删除请求被拒绝
	m := regexp.MustCompile(`<span class="badge bg-azure-lt me-1">参与</span><a href="/records/(\d+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("participated record link not found")
	}
	code, detail := emp.get("/records/" + m[1])
	if code != 200 || strings.Contains(detail, `data-action="delete"`) || strings.Contains(detail, "/edit\"") {
		t.Fatalf("participant detail: %d", code)
	}
	if code, _ := emp.post("/records/ajax", "application/json", `{"action":"delete","id":`+m[1]+`}`, true); code != 403 {
		t.Fatalf("participant delete = %d", code)
	}
	// 创建者删除自己的记录
	own := regexp.MustCompile(`<td class="wl-table-content"><a href="/records/(\d+)"`).FindStringSubmatch(page)
	if own == nil {
		t.Fatal("own record not found")
	}
	emp.get("/records/" + own[1])
	if code, body := emp.post("/records/ajax", "application/json", `{"action":"delete","id":`+own[1]+`}`, true); code != 200 || !strings.Contains(body, "已删除") {
		t.Fatalf("creator delete: %d %s", code, body)
	}
	if code, _ := emp.get("/records/" + own[1]); code != 404 {
		t.Fatalf("deleted record = %d", code)
	}
}

func TestPositionAjax(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	c.get("/positions")
	if code, body := c.post("/positions/ajax", "application/json", `{"action":"save","name":"班组长","role":"employee","sort_order":5,"is_active":true}`, true); code != 200 {
		t.Fatalf("create position: %d %s", code, body)
	}
	if code, body := c.post("/positions/ajax", "application/json", `{"action":"save","name":"","role":"boss"}`, true); code != 422 || !strings.Contains(body, "role") {
		t.Fatalf("invalid position: %d %s", code, body)
	}
	_, page := c.get("/people/3/edit")
	if !strings.Contains(page, `name="position_id"`) || !strings.Contains(page, "班组长（普通成员）") {
		t.Fatal("person form should offer positions")
	}
	if code, body := c.post("/people/ajax", "application/json", `{"action":"update","id":3,"username":"zhangsan","name":"张三","employee_no":"E1001","position_id":0,"is_active":true}`, true); code != 422 || !strings.Contains(body, "position_id") {
		t.Fatalf("missing position: %d %s", code, body)
	}
}

func TestNewRecordDefaultDifficulty(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	_, page := c.get("/records/create")
	if !regexp.MustCompile(`name="difficulty" value="1" class="form-selectgroup-input" checked`).MatchString(page) {
		t.Fatal("new record should default to difficulty 1")
	}
	if regexp.MustCompile(`name="difficulty" value="3" class="form-selectgroup-input" checked`).MatchString(page) {
		t.Fatal("difficulty 3 should not be preselected")
	}
}

func TestVersionLabelSingleV(t *testing.T) {
	old := Version
	Version = "v1.4.0"
	t.Cleanup(func() { Version = old })
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	for _, p := range []string{"/", "/settings"} {
		_, page := c.get(p)
		if !strings.Contains(page, "v1.4.0") || strings.Contains(page, "vv1.4.0") {
			t.Fatalf("%s version label wrong", p)
		}
	}
	_, page := newClient(t, srv.URL).get("/login")
	if !strings.Contains(page, "· v1.4.0") || strings.Contains(page, "vv1.4.0") {
		t.Fatal("login page version label wrong")
	}
}

func TestCategoryDepartmentAjaxAndBackupPage(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	_, page := c.get("/categories")
	if !strings.Contains(page, `name="department_id"`) || !strings.Contains(page, "还没有指定所属部门") {
		t.Fatal("categories page should ask for departments")
	}
	if code, body := c.post("/categories/ajax", "application/json", `{"action":"save_work","name":"无部门分类","is_active":true}`, true); code != 422 || !strings.Contains(body, "department_id") {
		t.Fatalf("category without department: %d %s", code, body)
	}
	if code, body := c.post("/categories/ajax", "application/json", `{"action":"save_work","name":"部门分类","department_id":1,"is_active":true}`, true); code != 200 {
		t.Fatalf("category with department: %d %s", code, body)
	}
	if code, _ := c.get("/categories?dept=none"); code != 200 {
		t.Fatal("filter unassigned")
	}
	_, page = c.get("/backup")
	if !strings.Contains(page, `data-action="save_auto"`) || !strings.Contains(page, `name="ftp_host"`) {
		t.Fatal("backup page should have auto backup settings")
	}
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"save_auto","auto_backup_enabled":true,"auto_backup_time":"25:00","ftp_host":"ftp://x/y"}`, true); code != 422 || !strings.Contains(body, "auto_backup_time") || !strings.Contains(body, "ftp_host") {
		t.Fatalf("invalid auto backup: %d %s", code, body)
	}
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"save_auto","auto_backup_enabled":true,"auto_backup_time":"03:30","keep_local":5,"keep_remote":9,"ftp_host":"","ftp_port":21}`, true); code != 200 {
		t.Fatalf("save auto backup: %d %s", code, body)
	}
	if code, body := c.post("/backup/ajax", "application/json", `{"action":"run_auto"}`, true); code != 200 || !strings.Contains(body, "本地备份已生成") {
		t.Fatalf("run auto backup: %d %s", code, body)
	}
	_, page = c.get("/backup")
	if !strings.Contains(page, "下次") || !strings.Contains(page, "每日自动备份") {
		t.Fatal("backup page should show schedule and auto file")
	}
}

func TestCategoryTreePage(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	code, page := c.get("/categories")
	if code != 200 {
		t.Fatalf("categories page: %d", code)
	}
	for _, want := range []string{`data-tree-key="d1"`, `data-tree-key="none"`, `name="has_subcategories"`, "有子分类", "新增子分类"} {
		if !strings.Contains(page, want) {
			t.Fatalf("tree page missing %q", want)
		}
	}
	for _, bad := range []string{"集客统计", `name="is_customer_project"`, "集客统计口径"} {
		if strings.Contains(page, bad) {
			t.Fatalf("tree page still contains %q", bad)
		}
	}
	// 未勾选“有子分类”的分类不能新建子分类（日常维护 id 2）
	if code, body := c.post("/categories/ajax", "application/json", `{"action":"save_project","work_category_id":2,"name":"机房巡检","is_active":true}`, true); code != 422 || !strings.Contains(body, "有子分类") {
		t.Fatalf("subcategory under unchecked category: %d %s", code, body)
	}
	// 筛选后保存仍回到该部门
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/categories/ajax", strings.NewReader(`{"action":"save_work","name":"树状新分类","department_id":1,"has_subcategories":true,"is_active":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", c.csrf)
	req.Header.Set("Referer", srv.URL+"/categories?dept=1")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"redirect":"/categories?dept=1"`) {
		t.Fatalf("redirect should keep filter: %s", b)
	}
}

func TestHideRecordAjaxAndListIcons(t *testing.T) {
	srv, _ := setup(t)
	c := login(t, srv, "admin", "Admin12345")
	_, page := c.get("/records")
	if !strings.Contains(page, "ti-pencil") || !strings.Contains(page, `data-action="hide"`) {
		t.Fatal("record list should show pencil icon and hide toggle")
	}
	if code, body := c.post("/records/ajax", "application/json", `{"action":"hide","id":1,"hidden":true}`, true); code != 200 {
		t.Fatalf("hide: %d %s", code, body)
	}
	_, page = c.get("/records/1")
	if !strings.Contains(page, "已隐藏") || !strings.Contains(page, "取消隐藏") {
		t.Fatal("detail page should show hidden state")
	}
	_, page = c.get("/records")
	if !strings.Contains(page, "wl-row-hidden") || !strings.Contains(page, ">隐藏</span>") {
		t.Fatal("list should mark hidden record")
	}
	if code, body := c.post("/records/ajax", "application/json", `{"action":"hide","id":0}`, true); code != 422 {
		t.Fatalf("invalid hide: %d %s", code, body)
	}
	_, page = c.get("/settings")
	if !strings.Contains(page, `name="leader_can_hide"`) {
		t.Fatal("settings should have leader_can_hide switch")
	}
}

// 手机与电脑两套布局：底部标签栏、“更多”菜单、台账卡片、可折叠筛选栏、固定保存栏。
func TestResponsiveLayout(t *testing.T) {
	srv, demo := setup(t)
	admin := login(t, srv, "admin", "Admin12345")
	_, page := admin.get("/records")
	for _, want := range []string{
		`class="wl-tabbar d-lg-none`, `id="wl-more"`, `class="wl-sheet-item`, ">人员管理</span>", // 管理员的“更多”菜单含管理页面
		`class="wl-record-cards d-md-none"`, `class="table-responsive d-none d-md-block"`,
		`id="wl-record-filter"`, `wl-filter-toggle`, `class="nav-link"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("records page missing %q", want)
		}
	}
	if strings.Contains(page, "navbar-toggler") {
		t.Fatal("top menu toggler should be replaced by the bottom tab bar")
	}
	if !strings.Contains(page, `class="wl-top-menu-btn d-lg-none d-print-none" type="button" data-bs-toggle="offcanvas" data-bs-target="#wl-more"`) {
		t.Fatal("mobile top bar should have a menu button opening the 更多 sheet")
	}
	_, page = admin.get("/records/create")
	if !strings.Contains(page, `class="wl-savebar d-lg-none`) {
		t.Fatal("record form should have the mobile save bar")
	}
	_, page = admin.get("/reports/weekly")
	if !strings.Contains(page, `id="wl-report-filter"`) || !strings.Contains(page, "order-first order-lg-last") {
		t.Fatal("weekly report should collapse filters and move generate panel on mobile")
	}
	// 普通员工：底部第四个按钮是“周报中心”，“更多”菜单里没有管理页面
	emp := login(t, srv, "wangwu", demo)
	_, page = emp.get("/")
	if !strings.Contains(page, `class="wl-tab" href="/reports/weekly"`) && !strings.Contains(page, `class="wl-tab active" href="/reports/weekly"`) {
		t.Fatal("employee tab bar should link to weekly reports")
	}
	if strings.Contains(page, ">人员管理</span>") {
		t.Fatal("employee menu should not contain admin pages")
	}
}

// mcpCall 向 /mcp 发送一条 JSON-RPC 请求，返回 HTTP 状态码与解析后的响应。
func mcpCall(t *testing.T, base, token, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func mcpTool(t *testing.T, base, token, name, args string) map[string]any {
	t.Helper()
	code, out := mcpCall(t, base, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	if code != 200 || out["result"] == nil {
		t.Fatalf("%s: %d %v", name, code, out)
	}
	return out["result"].(map[string]any)
}

func TestMCPServer(t *testing.T) {
	srv, demo := setup(t)
	admin := login(t, srv, "admin", "Admin12345")
	emp := login(t, srv, "wangwu", demo)

	// 默认关闭：/mcp 拒绝，账号安全页不显示令牌功能
	if code, _ := mcpCall(t, srv.URL, "x", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 403 {
		t.Fatalf("disabled mcp: %d", code)
	}
	if code, body := emp.post("/security/ajax", "application/json", `{"action":"create_token","name":"x"}`, true); code == 200 {
		t.Fatalf("token created while disabled: %s", body)
	}
	if code, body := admin.post("/settings/ajax", "application/json", `{"action":"save_mcp","mcp_enabled":true}`, true); code != 200 {
		t.Fatalf("enable mcp: %d %s", code, body)
	}
	if _, page := emp.get("/security"); !strings.Contains(page, `data-action="create_token"`) {
		t.Fatal("security page should offer token creation")
	}
	code, body := emp.post("/security/ajax", "application/json", `{"action":"create_token","name":"我的 Claude"}`, true)
	if code != 200 {
		t.Fatalf("create token: %d %s", code, body)
	}
	var created struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &created)
	token := created.Data.Token
	if !strings.HasPrefix(token, "wlmcp_") {
		t.Fatalf("token = %q", token)
	}

	// 鉴权与来源
	if code, _ := mcpCall(t, srv.URL, "wlmcp_bad", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	if code, _ := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "https://evil.example"); code != 403 {
		t.Fatalf("foreign origin: %d", code)
	}
	// 握手、通知、工具列表
	code, out := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if code != 200 || out["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize: %d %v", code, out)
	}
	if code, _ := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Fatalf("notification: %d", code)
	}
	_, out = mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	raw, _ := json.Marshal(out)
	for _, name := range []string{"whoami", "list_records", "create_record", "generate_summary", "save_summary", "set_record_hidden"} {
		if !strings.Contains(string(raw), `"name":"`+name+`"`) {
			t.Fatalf("tools/list missing %s", name)
		}
	}
	if strings.Contains(string(raw), "delete") {
		t.Fatal("no delete tool should be offered")
	}
	_, out = mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if out["error"] == nil {
		t.Fatal("unknown method should error")
	}

	// 以王五的身份和权限工作
	who := mcpTool(t, srv.URL, token, "whoami", `{}`)["structuredContent"].(map[string]any)
	if who["username"] != "wangwu" || who["is_admin"] != false {
		t.Fatalf("whoami = %v", who)
	}
	if r := mcpTool(t, srv.URL, token, "list_records", `{"scope":"all"}`); r["isError"] != true {
		t.Fatal("employee should not list all records")
	}
	mine := mcpTool(t, srv.URL, token, "list_records", `{}`)["structuredContent"].(map[string]any)
	before := int(mine["total"].(float64))
	wangwu := strconv.FormatInt(int64(who["id"].(float64)), 10)
	created2 := mcpTool(t, srv.URL, token, "create_record", `{"work_category_id":3,"content":"通过 MCP 填写","work_at":"2026-11-03 09:30","difficulty":2,"participant_ids":[`+wangwu+`]}`)
	if created2["isError"] == true {
		t.Fatalf("create_record: %v", created2)
	}
	rid := created2["structuredContent"].(map[string]any)["id"].(float64)
	ridStr := strconv.FormatInt(int64(rid), 10)
	if r := mcpTool(t, srv.URL, token, "update_record", `{"id":`+ridStr+`,"content":"MCP 修改后的内容"}`); r["isError"] == true {
		t.Fatalf("update_record: %v", r)
	}
	rec := mcpTool(t, srv.URL, token, "get_record", `{"id":`+ridStr+`}`)["structuredContent"].(map[string]any)
	if rec["content"] != "MCP 修改后的内容" || rec["difficulty"].(float64) != 2 || rec["can_hide"] != true {
		t.Fatalf("record after update = %v", rec)
	}
	if r := mcpTool(t, srv.URL, token, "set_record_hidden", `{"id":`+ridStr+`,"hidden":true}`); r["isError"] == true {
		t.Fatalf("hide: %v", r)
	}
	if mine = mcpTool(t, srv.URL, token, "list_records", `{}`)["structuredContent"].(map[string]any); int(mine["total"].(float64)) != before+1 {
		t.Fatalf("records after create = %v", mine["total"])
	}
	// 越权：王五不能编辑别人的台账（台账 1 由他人创建）
	if r := mcpTool(t, srv.URL, token, "update_record", `{"id":1,"content":"越权"}`); r["isError"] != true {
		t.Fatal("employee edited someone else's record")
	}
	data := mcpTool(t, srv.URL, token, "get_report_data", `{"kind":"weekly","week_start":"2026-11-03"}`)
	if data["isError"] == true {
		t.Fatalf("get_report_data: %v", data)
	}
	saved := mcpTool(t, srv.URL, token, "save_summary", `{"kind":"weekly","week_start":"2026-11-03","content":"## 本周概览\n由 agent 撰写。"}`)
	if saved["isError"] == true {
		t.Fatalf("save_summary: %v", saved)
	}
	list := mcpTool(t, srv.URL, token, "list_reports", `{"kind":"weekly"}`)["structuredContent"].(map[string]any)
	if len(list["reports"].([]any)) == 0 {
		t.Fatal("saved summary not listed")
	}
	cats := mcpTool(t, srv.URL, token, "list_categories", `{}`)["structuredContent"].(map[string]any)
	if len(cats["categories"].([]any)) == 0 {
		t.Fatal("no categories")
	}

	// 吊销后失效；关闭服务后失效
	if _, page := emp.get("/security"); !strings.Contains(page, "我的 Claude") {
		t.Fatal("token not listed")
	}
	if code, body := admin.post("/settings/ajax", "application/json", `{"action":"save_mcp","mcp_enabled":false}`, true); code != 200 {
		t.Fatalf("disable mcp: %d %s", code, body)
	}
	if code, _ := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 403 {
		t.Fatalf("mcp disabled but token works: %d", code)
	}
	admin.post("/settings/ajax", "application/json", `{"action":"save_mcp","mcp_enabled":true}`, true)
	if code, _ := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 200 {
		t.Fatalf("token should work again after re-enable: %d", code)
	}
	emp.post("/security/ajax", "application/json", `{"action":"revoke_token","id":1}`, true)
	if code, _ := mcpCall(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 401 {
		t.Fatalf("revoked token works: %d", code)
	}
}

func TestPromptSettingsAndAPIInstructions(t *testing.T) {
	srv, _ := setup(t)
	admin := login(t, srv, "admin", "Admin12345")
	_, page := admin.get("/settings")
	for _, want := range []string{`data-action="save_prompt"`, `id="prompt-pane-annual"`, `data-copy-target="#api-curl"`, `id="mcp"`, "调用示例（命令行）"} {
		if !strings.Contains(page, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if code, body := admin.post("/settings/ajax", "application/json", `{"action":"save_prompt","kind":"weekly","intro":"请写给分管领导看的周报。","style_concise":"","style_normal":"","style_detailed":"","structure":"","extra":"用第三人称。"}`, true); code != 200 {
		t.Fatalf("save prompt: %d %s", code, body)
	}
	if _, page = admin.get("/reports/weekly"); !strings.Contains(page, `name="instructions"`) {
		t.Fatal("generate form should have instructions")
	}
	// /api/v1 dry_run：带 instructions 时提示词包含自定义要求与本次补充要求
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/weekly-summary", strings.NewReader(`{"week_start":"2026-10-26","dry_run":true,"instructions":"突出机房改造"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"请写给分管领导看的周报。", "用第三人称。", "突出机房改造"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("api dry_run missing %q: %s", want, b)
		}
	}
}

// echoAI 假的 AI 服务：把收到的用户提示词原样作为“总结”返回，便于检查提示词内容。
func echoAI(t *testing.T) func(*config.Config) {
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		text := ""
		if len(req.Messages) > 1 {
			text = req.Messages[1].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": text}}}})
	}))
	t.Cleanup(ai.Close)
	return func(c *config.Config) {
		c.AI.BaseURL, c.AI.APIKey, c.AI.Model = ai.URL, "test-key", "echo"
	}
}

// 个人长期提示词：仅保存、生成时自动保存并使用、清空即不再使用、不同用户互不影响、MCP 生成也会带上。
func TestPersonalLongTermPrompt(t *testing.T) {
	srv, demo := setup(t, echoAI(t))
	admin := login(t, srv, "admin", "Admin12345")
	emp := login(t, srv, "wangwu", demo)

	if code, body := emp.post("/reports/weekly/ajax", "application/json", `{"action":"save_prompt","personal_prompt":"按已完成、进行中、下周计划三部分写"}`, true); code != 200 {
		t.Fatalf("save personal prompt: %d %s", code, body)
	}
	if _, page := emp.get("/reports/weekly"); !strings.Contains(page, "按已完成、进行中、下周计划三部分写</textarea>") {
		t.Fatal("weekly page should prefill the saved personal prompt")
	}
	if _, page := emp.get("/reports/yearly"); strings.Contains(page, "按已完成、进行中、下周计划三部分写") {
		t.Fatal("personal prompt should be per report kind")
	}
	if _, page := admin.get("/reports/weekly"); strings.Contains(page, "按已完成、进行中、下周计划三部分写") {
		t.Fatal("personal prompt should be per user")
	}
	// 生成时：表单里改过的长期提示词自动保存并使用，本次补充要求也带上
	code, body := emp.post("/reports/weekly/ajax", "application/json", `{"action":"generate","week_start":"2026-10-26","style":"normal","personal_prompt":"语气正式，分三部分","instructions":"重点写机房巡检"}`, true)
	if code != 200 {
		t.Fatalf("generate: %d %s", code, body)
	}
	var res struct {
		Redirect string `json:"redirect"`
	}
	_ = json.Unmarshal([]byte(body), &res)
	_, report := emp.get(res.Redirect)
	for _, want := range []string{"【个人长期要求】", "语气正式，分三部分", "【本次补充要求】", "重点写机房巡检", "优先级：本次补充要求 &gt; 个人长期要求"} {
		if !strings.Contains(report, want) {
			t.Fatalf("generated prompt missing %q", want)
		}
	}
	if _, page := emp.get("/reports/weekly"); !strings.Contains(page, "语气正式，分三部分</textarea>") || strings.Contains(page, "重点写机房巡检</textarea>") {
		t.Fatal("long-term prompt should be saved and the one-off instruction cleared")
	}
	// MCP 生成使用令牌持有人的长期提示词
	admin.post("/settings/ajax", "application/json", `{"action":"save_mcp","mcp_enabled":true}`, true)
	_, body = emp.post("/security/ajax", "application/json", `{"action":"create_token","name":"t"}`, true)
	var tk struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &tk)
	gen := mcpTool(t, srv.URL, tk.Data.Token, "generate_summary", `{"kind":"weekly","week_start":"2026-10-26"}`)
	if gen["isError"] == true || !strings.Contains(gen["structuredContent"].(map[string]any)["content"].(string), "语气正式，分三部分") {
		t.Fatalf("mcp generate should use personal prompt: %v", gen)
	}
	// 清空后保存即不再使用
	emp.post("/reports/weekly/ajax", "application/json", `{"action":"save_prompt","personal_prompt":""}`, true)
	gen = mcpTool(t, srv.URL, tk.Data.Token, "generate_summary", `{"kind":"weekly","week_start":"2026-10-26"}`)
	if strings.Contains(gen["structuredContent"].(map[string]any)["content"].(string), "【个人长期要求】") {
		t.Fatal("cleared personal prompt still used")
	}
}
