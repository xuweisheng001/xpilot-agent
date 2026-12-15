package router

import (
	"context"
	"fmt"
	"time"

	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
)

// Answer 尝试用规则直达的方式回答。第二个返回值表示是否已处理。
//
// 直达路径的特点：**零 token、零幻觉**。所有数字来自数据库与 CEL，
// 不经过任何模型。这也是分流的核心价值——省下的不只是钱，还有出错的面。
func Answer(ctx context.Context, st *store.Store, eng *rules.Engine, text string) (string, bool) {
	d := Classify(text)
	if !d.Confident() {
		return "", false
	}

	dev, err := st.Device(ctx, d.SN)
	if err != nil {
		// 设备不存在也是一种明确答复，不需要惊动模型
		return fmt.Sprintf("没有查到序列号为 %s 的设备，请确认 S/N 是否准确。", d.SN), true
	}

	switch d.Intent {
	case IntentDevice:
		care := "未绑定"
		if dev.CareBound {
			care = "已绑定"
		}
		return fmt.Sprintf(
			"设备 %s：型号 %s，购买渠道 %s，收货日期 %s，xTool Care %s。",
			dev.SN, dev.Model, dev.PurchaseChannel,
			time.Unix(dev.ReceiveTS, 0).Format("2006-01-02"), care,
		), true

	case IntentCare:
		if dev.CareBound {
			return fmt.Sprintf("设备 %s 已绑定 xTool Care，延保与意外损坏权益生效中。", dev.SN), true
		}
		return fmt.Sprintf("设备 %s 没有绑定 xTool Care，只有基础保修。", dev.SN), true

	case IntentWarranty:
		days, known, err := st.WarrantyDays(ctx, dev.Model, "main")
		if err != nil || !known {
			return "", false // 矩阵缺数据时不猜，交回模型/人工
		}
		deadline := time.Unix(dev.ReceiveTS, 0).AddDate(0, 0, days)

		inWarranty, err := eng.EvalBool(ctx, "warranty", map[string]any{
			"channel":    dev.PurchaseChannel,
			"model":      dev.Model,
			"category":   "main",
			"receive_ts": dev.ReceiveTS,
			"now_ts":     time.Now().Unix(),
			"consumable": false,
			"accessory":  false,
			"warranty_days": map[string]map[string]int64{
				dev.Model: {"main": int64(days)},
			},
		})
		if err != nil {
			return "", false
		}

		status := "已过保"
		if inWarranty {
			status = "在保"
		}
		return fmt.Sprintf("设备 %s（%s）整机保修 %d 天，截止 %s，当前%s。",
			dev.SN, dev.Model, days, deadline.Format("2006-01-02"), status), true
	}

	return "", false
}
