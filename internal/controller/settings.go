package controller

import (
	"work-ledger/internal/service"
	"work-ledger/internal/validator"
	"work-ledger/internal/web"
)

func (c *Controllers) registerSettings(app *web.App) {
	app.Page("/settings", web.Admin, c.settingsPage)
	app.Ajax("/settings/ajax", web.Admin, web.Actions{
		"save_week_cycle":  {Validate: validator.WeekCycle, Handle: c.saveWeekCycle},
		"save_auto":        {Validate: validator.AutoReport, Handle: c.saveAuto},
		"save_permissions": {Validate: validator.Permissions, Handle: c.savePermissions},
		"save_prompt":      {Validate: validator.Prompt, Handle: c.savePrompt},
		"reset_prompt":     {Validate: validator.PromptKind, Handle: c.resetPrompt},
		"save_mcp":         {Validate: validator.MCPSetting, Handle: c.saveMCP},
	})
}

func (c *Controllers) settingsPage(ctx *web.Ctx) error {
	counts, err := c.S.Core.SystemCounts()
	if err != nil {
		return err
	}
	cfg := c.S.Core.Cfg
	dbKind, dbWhere := c.S.Backup.DBInfo()
	prompts := make([]map[string]any, 0, len(service.PromptKinds))
	for _, k := range service.PromptKinds {
		prompts = append(prompts, map[string]any{"Key": k.Key, "Label": k.Label, "Tpl": c.S.Settings.PromptTemplate(k.Kind),
			"Default": service.DefaultPrompt(k.Kind), "Custom": c.S.Settings.PromptCustomized(k.Kind), "Rules": service.SystemRules(k.Kind)})
	}
	return ctx.Render("settings/index", map[string]any{
		"PageTitle": "系统与 AI", "Active": "settings", "DBKind": dbKind, "Prompts": prompts, "MCPEnabled": c.S.Settings.MCPEnabled(),
		"AIReady": c.S.AI.Configured(), "TokenReady": cfg.AI.APIToken != "", "KeyReady": cfg.AI.APIKey != "",
		"AIBaseURL": cfg.AI.BaseURL, "AIModel": cfg.AI.Model, "AppURL": cfg.App.URL, "Timezone": cfg.App.Timezone,
		"ListenAddr": cfg.App.ListenAddr, "Home": cfg.Paths.Home, "EnvFile": cfg.Paths.EnvFile, "DBPath": dbWhere,
		"WeekStart": c.S.Settings.WeekStartDay(), "WeekEnd": c.S.Settings.WeekEndDay(), "CycleLabel": c.S.Settings.WeekCycleLabel(),
		"Counts": counts, "LeaderCanEdit": c.S.Settings.LeaderCanEdit(), "LeaderCanDelete": c.S.Settings.LeaderCanDelete(), "LeaderCanHide": c.S.Settings.LeaderCanHide(), "Auto": c.S.Scheduler.Auto(), "Last": c.S.Scheduler.LastStatus(), "Styles": reportStyles,
	})
}

func (c *Controllers) saveWeekCycle(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.WeekCycleInput)
	if err := c.S.Settings.SaveWeekCycle(p.Start, p.End); err != nil {
		return nil, err
	}
	return web.Result{Message: "周报统计周期已更新为：" + c.S.Settings.WeekCycleLabel() + "。", Redirect: "/settings", FlashOnRedirect: true}, nil
}

func (c *Controllers) savePermissions(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.PermissionsInput)
	if err := c.S.Settings.SetLeaderPermissions(p.LeaderCanEdit, p.LeaderCanDelete, p.LeaderCanHide); err != nil {
		return nil, err
	}
	onOff := func(b bool) string {
		if b {
			return "允许"
		}
		return "不允许"
	}
	msg := "领导权限已保存：修改下属台账 " + onOff(p.LeaderCanEdit) + "，删除下属台账 " + onOff(p.LeaderCanDelete) + "，隐藏下属台账 " + onOff(p.LeaderCanHide) + "。"
	return web.Result{Message: msg, Redirect: "/settings", FlashOnRedirect: true}, nil
}

func (c *Controllers) saveAuto(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.AutoReportInput)
	err := c.S.Scheduler.SaveAuto(service.AutoSettings{
		WeeklyEnabled: p.WeeklyEnabled, WeeklyDelay: p.WeeklyDelay, WeeklyTime: p.WeeklyTime, WeeklyStyle: p.WeeklyStyle,
		YearlyEnabled: p.YearlyEnabled, YearlyDay: p.YearlyDay, YearlyTime: p.YearlyTime, YearlyStyle: p.YearlyStyle,
	})
	if err != nil {
		return nil, err
	}
	return web.Result{Message: "自动生成设置已保存。", Redirect: "/settings", FlashOnRedirect: true}, nil
}

// savePrompt 保存某类总结的写作要求（与默认相同的项自动恢复为默认）。
func (c *Controllers) savePrompt(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.PromptInput)
	kind, _ := service.PromptKindByKey(p.Kind)
	tpl := service.PromptTemplate{Intro: p.Intro, Structure: p.Structure, Extra: p.Extra,
		Styles: map[string]string{"concise": p.StyleConcise, "normal": p.StyleNormal, "detailed": p.StyleDetailed}}
	if err := c.S.Settings.SavePromptTemplate(kind, tpl); err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("prompt template saved", "kind", p.Kind, "by", ctx.User.Str("username"))
	return web.Result{Message: "写作要求已保存，之后生成的总结将使用新的要求。", Redirect: "/settings#prompts-" + p.Kind, FlashOnRedirect: true}, nil
}

// resetPrompt 恢复某类总结的全部默认写作要求。
func (c *Controllers) resetPrompt(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.PromptKindInput)
	kind, _ := service.PromptKindByKey(p.Kind)
	if err := c.S.Settings.ResetPromptTemplate(kind); err != nil {
		return nil, err
	}
	return web.Result{Message: "已恢复默认写作要求。", Redirect: "/settings#prompts-" + p.Kind, FlashOnRedirect: true}, nil
}

// saveMCP 启用 / 关闭 MCP 服务。
func (c *Controllers) saveMCP(ctx *web.Ctx, in any) (any, error) {
	p := in.(validator.MCPSettingInput)
	if err := c.S.Settings.SetMCPEnabled(p.Enabled); err != nil {
		return nil, err
	}
	c.S.Core.Log.Info("mcp setting saved", "enabled", p.Enabled, "by", ctx.User.Str("username"))
	msg := "MCP 服务已关闭，所有令牌暂时失效（重新开启后恢复）。"
	if p.Enabled {
		msg = "MCP 服务已启用，用户可在“账号安全”中生成个人访问令牌。"
	}
	return web.Result{Message: msg, Redirect: "/settings#mcp", FlashOnRedirect: true}, nil
}
