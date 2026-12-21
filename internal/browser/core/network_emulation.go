package core

import (
	"context"
	"errors"
	"strings"
)

// NetworkPreset 是离线/限速仿真的预设档位名（SPEC-054，档位名固定）。
type NetworkPreset string

const (
	// NetworkPresetOffline：完全离线（offline=true）。
	NetworkPresetOffline NetworkPreset = "offline"
	// NetworkPresetSlow3G：Slow 3G（latency 400ms，下行/上行 400kbps）。
	NetworkPresetSlow3G NetworkPreset = "slow-3G"
	// NetworkPresetFast3G：Fast 3G（latency 150ms，下行 1.6Mbps / 上行 750kbps）。
	NetworkPresetFast3G NetworkPreset = "fast-3G"
	// NetworkPresetNeutral：恢复默认（不离线、零延迟、上下行不限）。
	NetworkPresetNeutral NetworkPreset = "neutral"
)

// 预设档位数值（SPEC-054 附录 A；对应 Chrome DevTools 网络节流预设：
// Slow 3G=400kbps/400kbps/400ms，Fast 3G=1.6Mbps/750kbps/150ms）。
// 带宽单位为 bytes/s，-1 表示不限。
const (
	// NetworkUnlimitedThroughput 表示该方向带宽不限（映射到 CDP 的 -1）。
	NetworkUnlimitedThroughput int64 = -1

	// offline 档：断网，带宽字段按 CDP 离线形态取 0。
	NetworkOfflineLatency            int64 = 0
	NetworkOfflineDownloadThroughput int64 = 0
	NetworkOfflineUploadThroughput   int64 = 0

	// slow-3G 档：400ms / 400kbps 下行 / 400kbps 上行。
	NetworkSlow3GLatency            int64 = 400
	NetworkSlow3GDownloadThroughput int64 = 51200
	NetworkSlow3GUploadThroughput   int64 = 51200

	// fast-3G 档：150ms / 1.6Mbps 下行 / 750kbps 上行。
	NetworkFast3GLatency            int64 = 150
	NetworkFast3GDownloadThroughput int64 = 204800
	NetworkFast3GUploadThroughput   int64 = 96000

	// neutral 档：不限速、不离线。
	NetworkNeutralLatency            int64 = 0
	NetworkNeutralDownloadThroughput int64 = NetworkUnlimitedThroughput
	NetworkNeutralUploadThroughput   int64 = NetworkUnlimitedThroughput
)

// NetworkConditions 是离线/限速仿真的条件（SPEC-054）。
//
// 两种用法二选一：
//   - 预设：只填 Preset（offline / slow-3G / fast-3G / neutral），Normalize 展开为固定数值；
//   - 自定义：Preset 为空，填 Latency（毫秒）与 DownloadThroughput/UploadThroughput
//     （bytes/s，-1 表示不限）；非离线时零带宽非法，需显式用 -1；
//     Latency>0 时 DownloadThroughput 不能为 -1（Chromium 109 下该组合会导致请求挂起）。
type NetworkConditions struct {
	// Preset 是预设档位名；非空时与自定义数值字段互斥。
	Preset NetworkPreset `json:"preset,omitempty"`
	// Offline 表示断网。
	Offline bool `json:"offline,omitempty"`
	// Latency 是附加往返延迟（毫秒）。
	Latency int64 `json:"latency,omitempty"`
	// DownloadThroughput 是下行带宽（bytes/s，-1 表示不限）。
	DownloadThroughput int64 `json:"download_throughput,omitempty"`
	// UploadThroughput 是上行带宽（bytes/s，-1 表示不限）。
	UploadThroughput int64 `json:"upload_throughput,omitempty"`
}

// Normalize 校验并展开条件，返回可直接下发的副本；非法输入 fail fast。
func (c NetworkConditions) Normalize() (NetworkConditions, error) {
	preset := NetworkPreset(strings.TrimSpace(string(c.Preset)))
	if preset != "" {
		if c.Offline || c.Latency != 0 || c.DownloadThroughput != 0 || c.UploadThroughput != 0 {
			return NetworkConditions{}, newNetworkConditionsInvalid("预设档位不能同时携带自定义数值")
		}
		return c.expandPreset(preset)
	}
	if c.Latency < 0 {
		return NetworkConditions{}, newNetworkConditionsInvalid("latency 不能为负数")
	}
	if c.DownloadThroughput < NetworkUnlimitedThroughput {
		return NetworkConditions{}, newNetworkConditionsInvalid("downloadThroughput 必须 >= -1（-1 表示不限）")
	}
	if c.UploadThroughput < NetworkUnlimitedThroughput {
		return NetworkConditions{}, newNetworkConditionsInvalid("uploadThroughput 必须 >= -1（-1 表示不限）")
	}
	if !c.Offline {
		if c.DownloadThroughput == 0 {
			return NetworkConditions{}, newNetworkConditionsInvalid("自定义限速下 downloadThroughput 不能为 0（不限请用 -1）")
		}
		if c.UploadThroughput == 0 {
			return NetworkConditions{}, newNetworkConditionsInvalid("自定义限速下 uploadThroughput 不能为 0（不限请用 -1）")
		}
		// Chromium 109 实测（SPEC-054）：latency>0 且 downloadThroughput=-1 时请求会挂起（20s 无响应），
		// 不限下行时须显式给正带宽或把 latency 设为 0。
		if c.Latency > 0 && c.DownloadThroughput == NetworkUnlimitedThroughput {
			return NetworkConditions{}, newNetworkConditionsInvalid("latency>0 时 downloadThroughput 不能为 -1（Chromium 109 下该组合会导致请求挂起）")
		}
	}
	c.Preset = ""
	return c, nil
}

// expandPreset 把预设档位名展开为固定数值；未知档位 fail fast。
func (c NetworkConditions) expandPreset(p NetworkPreset) (NetworkConditions, error) {
	switch p {
	case NetworkPresetOffline:
		return NetworkConditions{
			Preset:             p,
			Offline:            true,
			Latency:            NetworkOfflineLatency,
			DownloadThroughput: NetworkOfflineDownloadThroughput,
			UploadThroughput:   NetworkOfflineUploadThroughput,
		}, nil
	case NetworkPresetSlow3G:
		return NetworkConditions{
			Preset:             p,
			Latency:            NetworkSlow3GLatency,
			DownloadThroughput: NetworkSlow3GDownloadThroughput,
			UploadThroughput:   NetworkSlow3GUploadThroughput,
		}, nil
	case NetworkPresetFast3G:
		return NetworkConditions{
			Preset:             p,
			Latency:            NetworkFast3GLatency,
			DownloadThroughput: NetworkFast3GDownloadThroughput,
			UploadThroughput:   NetworkFast3GUploadThroughput,
		}, nil
	case NetworkPresetNeutral:
		return NetworkConditions{
			Preset:             p,
			Latency:            NetworkNeutralLatency,
			DownloadThroughput: NetworkNeutralDownloadThroughput,
			UploadThroughput:   NetworkNeutralUploadThroughput,
		}, nil
	default:
		return NetworkConditions{}, newNetworkConditionsInvalid(
			"未知的网络预设档位：" + string(p) + "（支持 offline/slow-3G/fast-3G/neutral）")
	}
}

// IsNeutral 报告条件是否等价于默认状态（不离线、零延迟、上下行不限）。
func (c NetworkConditions) IsNeutral() bool {
	return !c.Offline && c.Latency == 0 &&
		c.DownloadThroughput == NetworkUnlimitedThroughput &&
		c.UploadThroughput == NetworkUnlimitedThroughput
}

// Validate 报告条件是否满足规范化约束。
func (c NetworkConditions) Validate() error {
	_, err := c.Normalize()
	return err
}

// newNetworkConditionsInvalid 构造条件非法错误（SPEC-054 不新增错误码，沿用通用 unknown + Hint）。
func newNetworkConditionsInvalid(reason string) *PwError {
	return &PwError{
		Kind:  CodeUnknown,
		Op:    "network_emulation",
		Cause: errors.New(reason),
		Hint:  "预设档位用 offline/slow-3G/fast-3G/neutral；自定义请填非负 latency 与非零（或 -1 不限）的 download/upload 带宽（latency>0 时 download 须为正带宽）",
	}
}

// NetworkEmulator 是 M4 离线/限速与 Service Worker 控制的可选 Context 扩展接口（SPEC-054）。
//
// 保持既有 Context 接口签名不变：调用方对 core.Context 做类型断言后使用；
// 条件与 bypass 状态挂在 Context 上，限速/离线按 context 对全部 live session 生效。
type NetworkEmulator interface {
	// SetServiceWorkerBypass 对 context 下全部 live session 下发 Network.setBypassServiceWorker。
	SetServiceWorkerBypass(ctx context.Context, bypass bool) error
	// UnregisterServiceWorkers 按 origin 对全部 live page 的 root session 下发
	// ServiceWorker.enable + ServiceWorker.unregister（scopeURL=origin+"/"）。
	UnregisterServiceWorkers(ctx context.Context, origin string) error
	// EmulateNetwork 对 context 下全部 live session 下发 Network.emulateNetworkConditions；
	// neutral 恢复默认条件（offline=false、latency=0、throughput=-1）。
	EmulateNetwork(ctx context.Context, cond NetworkConditions) error
	// CurrentNetworkConditions 返回当前生效条件与是否已设置（供状态查询与新建页面补发）。
	CurrentNetworkConditions() (NetworkConditions, bool)
}
