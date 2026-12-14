package router_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"xtool/agent-mvp/internal/router"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
)

func setup(t *testing.T) (*store.Store, *rules.Engine) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "route.db"))
	if err != nil {
		t.Fatalf("打开数据库: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	eng, err := rules.New()
	if err != nil {
		t.Fatalf("编译规则: %v", err)
	}
	return st, eng
}

func TestClassify(t *testing.T) {
	cases := []struct {
		text      string
		want      router.Intent
		confident bool
	}{
		{"SN-M1-0001 的保修期到什么时候？", router.IntentWarranty, true},
		{"SN-P2-0002 还在保吗", router.IntentWarranty, true},
		{"SN-M1-0004 which model is it", router.IntentDevice, true},
		{"SN-M1-0001 绑了 Care 吗", router.IntentCare, true},
		// 没有 S/N：意图明确也不能直达，因为不知道问的是哪台机器
		{"保修期是多久", router.IntentWarranty, false},
		{"雕刻边缘模糊是什么原因", router.IntentUnknown, false},
	}
	for _, c := range cases {
		d := router.Classify(c.text)
		if d.Intent != c.want {
			t.Errorf("%q: 意图 %s，期望 %s", c.text, d.Intent, c.want)
		}
		if d.Confident() != c.confident {
			t.Errorf("%q: confident=%v，期望 %v", c.text, d.Confident(), c.confident)
		}
	}
}

func TestExtractSN(t *testing.T) {
	for _, text := range []string{
		"SN-M1-0001 的保修期",
		"帮我查 sn-m1-0001 还在保吗",
		"序列号SN-P2-0002，问下型号",
	} {
		if got := router.Classify(text).SN; !strings.HasPrefix(got, "SN-") {
			t.Errorf("%q 没抽到 S/N，实际 %q", text, got)
		}
	}
}

func TestAnswerWarranty(t *testing.T) {
	st, eng := setup(t)

	out, handled := router.Answer(context.Background(), st, eng, "SN-M1-0001 的保修期到什么时候？")
	if !handled {
		t.Fatal("应走直达路径")
	}
	for _, must := range []string{"SN-M1-0001", "365", "在保"} {
		if !strings.Contains(out, must) {
			t.Errorf("回答里缺少 %q：%s", must, out)
		}
	}
}

func TestAnswerDeviceAndCare(t *testing.T) {
	st, eng := setup(t)

	out, handled := router.Answer(context.Background(), st, eng, "SN-P2-0002 的购买渠道是哪个")
	if !handled || !strings.Contains(out, "authorized_amazon") {
		t.Fatalf("设备档案回答不对: handled=%v out=%s", handled, out)
	}

	out, handled = router.Answer(context.Background(), st, eng, "SN-P2-0002 的 care 权益还在吗")
	if !handled || !strings.Contains(out, "已绑定") {
		t.Fatalf("Care 回答不对: handled=%v out=%s", handled, out)
	}
}

// 未知设备也是一种确定答案，不需要惊动模型。
func TestAnswerUnknownDevice(t *testing.T) {
	st, eng := setup(t)
	out, handled := router.Answer(context.Background(), st, eng, "SN-XX-9999 还在保吗")
	if !handled {
		t.Fatal("未知设备也应直达")
	}
	if !strings.Contains(out, "没有查到") {
		t.Fatalf("应明确说明没查到: %s", out)
	}
}

// 没有 S/N 的保修问题不能直达——误分流比多花 token 更糟。
func TestAnswerRequiresSN(t *testing.T) {
	st, eng := setup(t)
	if _, handled := router.Answer(context.Background(), st, eng, "保修期内换激光管要多少钱"); handled {
		t.Fatal("缺 S/N 时不应直达")
	}
}

// 复杂故障描述必须交回模型。
func TestAnswerLeavesComplexToModel(t *testing.T) {
	st, eng := setup(t)
	for _, q := range []string{
		"雕刻边缘模糊是什么原因",
		"排烟不畅，房间里全是味道",
		"SN-M1-0001 雕刻出来深浅不一",
	} {
		if _, handled := router.Answer(context.Background(), st, eng, q); handled {
			t.Errorf("%q 属于诊断问题，不应被规则截走", q)
		}
	}
}
