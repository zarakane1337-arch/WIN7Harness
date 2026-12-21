package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestCapabilitiesM2(t *testing.T) {
	if !CapabilitiesM2.Has(CapabilityContextIsolation) ||
		!CapabilitiesM2.Has(CapabilityOOPIF) ||
		!CapabilitiesM2.Has(CapabilityClosedShadow) {
		t.Fatalf("CapabilitiesM2 缺少 M2 能力位：%b", CapabilitiesM2)
	}
	var none Capability
	if none.Has(CapabilityContextIsolation) || none.Has(CapabilityOOPIF) {
		t.Fatal("零值不应声明任何能力")
	}
	onlyOOPIF := CapabilityOOPIF
	if !onlyOOPIF.Has(CapabilityOOPIF) || onlyOOPIF.Has(CapabilityContextIsolation) {
		t.Fatal("能力位集被错误合并")
	}
}

// SPEC-054：SW 控制与离线/限速能力位并入 CapabilitiesM4，不污染 M2/M3。
func TestEmulationCapabilityNetworkEmulation(t *testing.T) {
	if CapabilityNetworkEmulation == 0 {
		t.Fatal("CapabilityNetworkEmulation 不应为零值")
	}
	if !CapabilitiesM4.Has(CapabilityNetworkEmulation) {
		t.Fatalf("CapabilitiesM4 缺少 CapabilityNetworkEmulation：%b", CapabilitiesM4)
	}
	if CapabilitiesM3.Has(CapabilityNetworkEmulation) || CapabilitiesM2.Has(CapabilityNetworkEmulation) {
		t.Fatal("CapabilityNetworkEmulation 不应混入 M2/M3")
	}
	if !CapabilitiesM4.Has(CapabilityHAR) || !CapabilitiesM4.Has(CapabilityRoute) {
		t.Fatalf("CapabilitiesM4 既有能力位不应被破坏：%b", CapabilitiesM4)
	}
}

func TestUnsupportedChromium109Message(t *testing.T) {
	err := NewUnsupportedChromium109("new_context", "Context 隔离")
	if !IsCode(err, CodeUnsupported) {
		t.Fatalf("错误码=%s，期望 %s", err.Code(), CodeUnsupported)
	}
	if !strings.Contains(err.Error(), "该能力需要 chromium109") {
		t.Fatalf("错误消息缺少 chromium109 说明：%v", err)
	}
	wrapped := fmt.Errorf("外层包装: %w", err)
	if !IsCode(wrapped, CodeUnsupported) {
		t.Fatal("包装后应保留 unsupported_capability 错误码")
	}
}
