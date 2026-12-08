package service

import (
	"strings"
	"testing"
)

func TestPromptTemplateCustomization(t *testing.T) {
	s, _ := newTestServices(t)
	d, err := s.Weekly.Data("2026-10-26", "2026-11-01", ReportTarget{}, true, 100)
	if err != nil {
		t.Fatal(err)
	}
	def := s.Weekly.Prompt(d, "normal", "", "")
	if !strings.Contains(def[1].Content, DefaultPrompt(KindWeekly).Intro) || strings.Contains(def[1].Content, "【额外写作要求") {
		t.Fatal("default prompt wrong")
	}
	tpl := DefaultPrompt(KindWeekly)
	tpl.Intro = "请写一份给分管领导看的周报。"
	tpl.Styles["normal"] = "控制在 300 字以内。"
	tpl.Extra = "用第三人称。"
	if err := s.Settings.SavePromptTemplate(KindWeekly, tpl); err != nil {
		t.Fatal(err)
	}
	msgs := s.Weekly.Prompt(d, "normal", "", "重点写机房改造")
	user, system := msgs[1].Content, msgs[0].Content
	for _, want := range []string{"请写一份给分管领导看的周报。", "写作风格：控制在 300 字以内。", "【额外写作要求（管理员设置）】\n用第三人称。", "【本次补充要求】\n重点写机房改造", "【逐条工作台账】"} {
		if !strings.Contains(user, want) {
			t.Fatalf("user prompt missing %q:\n%s", want, user)
		}
	}
	// 固定规则不变，并声明写作要求不得违反硬性要求
	if !strings.HasPrefix(system, weeklySystem) || !strings.Contains(system, "以硬性要求为准") {
		t.Fatal("system rules should stay fixed")
	}
	custom := s.Settings.PromptCustomized(KindWeekly)
	if !custom["intro"] || !custom["style_normal"] || custom["structure"] || custom["style_concise"] {
		t.Fatalf("customized flags = %v", custom)
	}
	// 年度总结不受影响
	if got := s.Settings.PromptTemplate(KindAnnual).Intro; got != DefaultPrompt(KindAnnual).Intro {
		t.Fatalf("annual intro changed: %q", got)
	}
	// 超长被拒绝；全部恢复默认
	tpl.Extra = strings.Repeat("长", PromptFieldMax+1)
	if err := s.Settings.SavePromptTemplate(KindWeekly, tpl); err == nil {
		t.Fatal("too long field accepted")
	}
	if err := s.Settings.ResetPromptTemplate(KindWeekly); err != nil {
		t.Fatal(err)
	}
	if got := s.Settings.PromptTemplate(KindWeekly); got.Intro != DefaultPrompt(KindWeekly).Intro || got.Extra != "" {
		t.Fatalf("reset failed: %+v", got)
	}
	if _, err := CleanExtraInstruction(strings.Repeat("字", ExtraInstructionMax+1)); err == nil {
		t.Fatal("too long instruction accepted")
	}
}

func TestUserPromptStorageAndBackup(t *testing.T) {
	s, _ := newTestServices(t)
	zhang, lisi := userByName(t, s, "zhangsan"), userByName(t, s, "lisi")
	if err := s.Core.SaveUserPrompt(zhang.Int("id"), KindWeekly, "  按项目分组  "); err != nil {
		t.Fatal(err)
	}
	if err := s.Core.SaveUserPrompt(zhang.Int("id"), KindWeekly, "按项目分组，语气正式"); err != nil { // 覆盖
		t.Fatal(err)
	}
	if v, _ := s.Core.UserPrompt(zhang.Int("id"), KindWeekly); v != "按项目分组，语气正式" {
		t.Fatalf("weekly prompt = %q", v)
	}
	if v, _ := s.Core.UserPrompt(zhang.Int("id"), KindAnnual); v != "" {
		t.Fatal("annual should be empty")
	}
	if v, _ := s.Core.UserPrompt(lisi.Int("id"), KindWeekly); v != "" {
		t.Fatal("other users should not see it")
	}
	if err := s.Core.SaveUserPrompt(zhang.Int("id"), KindWeekly, strings.Repeat("长", UserPromptMax+1)); err == nil {
		t.Fatal("too long personal prompt accepted")
	}
	// 三层顺序
	d, _ := s.Weekly.Data("2026-10-26", "2026-11-01", ReportTarget{}, true, 100)
	tpl := DefaultPrompt(KindWeekly)
	tpl.Extra = "管理员要求"
	msgs := BuildPrompt(KindWeekly, d, "normal", PromptLimits{Weekly: 10}, tpl, "个人要求", "本次要求")
	u := msgs[1].Content
	a, b, c := strings.Index(u, "管理员要求"), strings.Index(u, "个人要求"), strings.Index(u, "本次要求")
	if a < 0 || !(a < b && b < c) || !strings.Contains(u, "优先级：本次补充要求 > 个人长期要求 > 额外写作要求（管理员设置）") {
		t.Fatalf("layer order wrong:\n%s", u)
	}
	// 备份往返保留
	raw, err := s.Backup.ExportJSON()
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.Backup.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Backup.Restore(data); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Core.UserPrompt(zhang.Int("id"), KindWeekly); v != "按项目分组，语气正式" {
		t.Fatalf("personal prompt lost after restore: %q", v)
	}
	// 清空即删除
	if err := s.Core.SaveUserPrompt(zhang.Int("id"), KindWeekly, ""); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Core.UserPrompt(zhang.Int("id"), KindWeekly); v != "" {
		t.Fatal("cleared prompt still present")
	}
}
