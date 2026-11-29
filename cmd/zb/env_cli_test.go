// env_cli_test.go：zb env add/list/show/rm 命令级路径（临时库，走真实 flag
// 解析与 store 写通道）：add 自动取号 env-<n>、tags 受控校验拒绝、防密红线
// 拒绝（正反例）、show/rm handle 寻址、rm 后幂等语义。
package main

import (
	"strings"
	"testing"

	"zb/internal/store"
)

func TestEnvCLILifecycle(t *testing.T) {
	data := t.TempDir()
	// add：位置参数=标题+正文，--tags 受控值。
	if err := cmdEnv([]string{"add", "--data", data, "--tags", "win",
		"从 Win 连 Mac", "ssh -p 22 user@host\n端口转发见 secret 备注"}); err != nil {
		t.Fatalf("env add: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, err := s.ListEntries(store.KindEnv)
	if err != nil || len(entries) != 1 {
		t.Fatalf("add 后应 1 条: %+v err=%v", entries, err)
	}
	e := entries[0]
	if e.Ref != "env-1" || e.Shard != "env" || e.Tags != "win" ||
		e.Title != "从 Win 连 Mac" || e.Summary != "ssh -p 22 user@host" {
		t.Fatalf("add 落库字段不符: %+v", e)
	}

	// add 第二条：自动取号递增。
	if err := cmdEnv([]string{"add", "--data", data, "第二条", "正文正文"}); err != nil {
		t.Fatalf("env add 第二条: %v", err)
	}
	entries, _ = s.ListEntries(store.KindEnv)
	if len(entries) != 2 || entries[1].Ref != "env-2" {
		t.Fatalf("取号应递增 env-2: %+v", entries)
	}

	// list：零报错（输出形态人工核）。
	if err := cmdEnv([]string{"list", "--data", data}); err != nil {
		t.Fatalf("env list: %v", err)
	}

	// show：handle 寻址读回全文（先种一条 lesson 供「非 env 拒绝」用例，
	// 再统一取句柄映射——早取会漏后种条目）。
	if _, _, err := s.PutEntry(store.Payload{Kind: store.KindLesson, Shard: "cpp", Ref: "1", Title: "L", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	handles, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	h := handles[e.EntryID]
	if h == "" {
		t.Fatalf("缺 handle: %s", e.EntryID)
	}
	if err := cmdEnv([]string{"show", "--data", data, h}); err != nil {
		t.Fatalf("env show: %v", err)
	}
	lessons, _ := s.ListEntries(store.KindLesson)
	if err := cmdEnv([]string{"show", "--data", data, handles[lessons[0].EntryID]}); err == nil ||
		!strings.Contains(err.Error(), "show 只支持 env") {
		t.Fatalf("show 非 env 应拒绝: %v", err)
	}

	// rm：--handle 寻址删除（转调 remove 继承 --yes）。
	if err := cmdEnv([]string{"rm", "--data", data, "--yes", "--handle", h}); err != nil {
		t.Fatalf("env rm: %v", err)
	}
	entries, _ = s.ListEntries(store.KindEnv)
	if len(entries) != 1 || entries[0].Ref != "env-2" {
		t.Fatalf("rm 后应剩 1 条 env-2: %+v", entries)
	}
	// rm 同 handle 再删 → 非零退出（条目已不存在）。
	if err := cmdEnv([]string{"rm", "--data", data, "--yes", "--handle", h}); err == nil {
		t.Fatal("重复 rm 应报错")
	}
}

// TestEnvCLISecretReject：防密红线——标题/正文命中密钥形态拒绝入库（正例
// 每形态至少 1 条），合法环境事实放行（反例）。
func TestEnvCLISecretReject(t *testing.T) {
	data := t.TempDir()
	// rejectSecretLike 单元级正反例（正则写完立即程序化自验）。
	for _, tc := range []struct {
		name, text string
		wantReject bool
	}{
		{"password 赋值", "数据库 password=abcd1234 见 wiki", true},
		{"password 冒号空格", "password: supersecret99", true},
		{"私钥块", "-----BEGIN RSA PRIVATE KEY-----", true},
		{"AWS key", "用 AKIAIOSFODNN7EXAMPLEQ 这把", true},
		{"token 赋值", "token=ghp_abcdefghijklmnopqrstuvwxyz012345", true},
		{"api_key 冒号", "api_key: sk-proj-abcdefghijklmnopqrstuvwx", true},
		{"合法 ssh 命令", "ssh -p 22 admin@192.0.2.10 用密钥文件登录", false},
		{"合法提法", "密码统一走 keychain，password 策略见 secret/", false},
		{"合法 token 提法", "token 过期后到控制台重新签发", false},
	} {
		err := rejectSecretLike(tc.text)
		if tc.wantReject && err == nil {
			t.Errorf("%s 应拒绝，却放行", tc.name)
		}
		if !tc.wantReject && err != nil {
			t.Errorf("%s 应放行，却拒绝: %v", tc.name, err)
		}
	}

	// CLI 级：密钥正文拒绝且零写入；非受控 tag 拒绝；合法条目放行。
	if err := cmdEnv([]string{"add", "--data", data, "带密钥标题", "password=abcd1234"}); err == nil ||
		!strings.Contains(err.Error(), "疑似密钥") {
		t.Fatalf("密钥正文应拒绝并提示: %v", err)
	}
	if err := cmdEnv([]string{"add", "--data", data, "--tags", "linux", "标题", "正文"}); err == nil ||
		!strings.Contains(err.Error(), "非法 tag") {
		t.Fatalf("非受控 tag 应拒绝: %v", err)
	}
	if err := cmdEnv([]string{"add", "--data", data, "远程通道示例", "agent 端口 <port> 反连"}); err != nil {
		t.Fatalf("合法环境事实应放行: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, _ := s.ListEntries(store.KindEnv)
	if len(entries) != 1 || entries[0].Title != "远程通道示例" {
		t.Fatalf("拒绝路径应零写入，仅合法 1 条: %+v", entries)
	}
}
