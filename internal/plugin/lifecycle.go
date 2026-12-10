package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"win7harness/internal/core"
)

// ManifestFor 读取某个安装版本的清单并做完整校验。
func ManifestFor(rec core.PluginConfig) (*Manifest, error) {
	id := strings.TrimSpace(rec.ID)
	version := strings.TrimSpace(rec.Version)
	if id == "" || version == "" {
		return nil, fmt.Errorf("插件记录不完整")
	}
	dir := VersionDir(id, version)
	data, err := os.ReadFile(ManifestPath(dir))
	if err != nil {
		return nil, fmt.Errorf("读取插件 %s 清单失败：%w", id, err)
	}
	m, err := ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("插件 %s 清单无效：%w", id, err)
	}
	if m.ID != id || m.Version != version {
		return nil, fmt.Errorf("插件 %s 清单与配置记录不一致", id)
	}
	if err := m.Validate(dir); err != nil {
		return nil, fmt.Errorf("插件 %s 路径校验失败：%w", id, err)
	}
	return m, nil
}

// MCPSpec 把已安装且启用的插件转换为 MCP 启动配置。
// 相对命令会解析为插件目录内的绝对路径，并把 Dir 设为版本目录。
func MCPSpec(rec core.PluginConfig) (core.MCPServer, error) {
	m, err := ManifestFor(rec)
	if err != nil {
		return core.MCPServer{}, err
	}
	root := VersionDir(m.ID, m.Version)
	cwd := strings.TrimSpace(m.MCP.Cwd)
	base := root
	if cwd != "" && cwd != "." {
		base = filepath.Join(root, filepath.FromSlash(cwd))
	}
	spec := m.ToMCPServer()
	spec.Dir = base
	cmd := strings.TrimSpace(spec.Command)
	if cmd != "" && !filepath.IsAbs(cmd) && (isRelativeCommand(cmd) || strings.ContainsAny(cmd, `/\`)) {
		spec.Command = filepath.Join(base, filepath.FromSlash(cmd))
	}
	return spec, nil
}

// SetEnabled 修改插件启用状态并保存；启用前校验清单可用。
func SetEnabled(cfg *core.Config, id string, enabled bool, save func(*core.Config) error) error {
	if cfg == nil || save == nil {
		return fmt.Errorf("插件状态失败：配置未加载")
	}
	id = strings.TrimSpace(id)
	idx := -1
	for i, p := range cfg.Plugins {
		if p.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("插件 %s 未安装", id)
	}
	if enabled {
		m, err := ManifestFor(cfg.Plugins[idx])
		if err != nil {
			return err
		}
		// 启用前再检测一次运行时：装完才卸载运行时也要拦住（SPEC-010）。
		if len(m.Runtime) > 0 {
			if _, rerr := CheckRuntime(VersionDir(m.ID, m.Version), m.Runtime); rerr != nil {
				return &Error{Stage: StageRuntime, PluginID: m.ID, Version: m.Version, Op: "enable", Err: rerr}
			}
		}
	}
	old := cfg.Plugins[idx].Enabled
	if old == enabled {
		return nil
	}
	cfg.Plugins[idx].Enabled = enabled
	if err := save(cfg); err != nil {
		cfg.Plugins[idx].Enabled = old
		return fmt.Errorf("保存插件状态失败：%w", err)
	}
	return nil
}

// Find 返回指定 ID 的插件记录。
func Find(cfg *core.Config, id string) (core.PluginConfig, bool) {
	if cfg == nil {
		return core.PluginConfig{}, false
	}
	id = strings.TrimSpace(id)
	for _, p := range cfg.Plugins {
		if p.ID == id {
			return p, true
		}
	}
	return core.PluginConfig{}, false
}

// Upgrade 用新包升级同 ID 插件：只接受更高版本，成功后保留一版回滚。
// 运行中拒绝由调用方（webchat）负责（SPEC-011 AC-8）。
func Upgrade(zipPath string, opts InstallOptions, cfg *core.Config, save func(*core.Config) error) (*Installed, error) {
	opts.Upgrade = true
	return InstallLocalWithOptions(zipPath, opts, cfg, save)
}

// Rollback 切回上一版本。只改配置、不动目录：
// 当前版本目录保留为新的 previous，失败时不改变可用版本（AC-5/AC-7）。
func Rollback(cfg *core.Config, id string, save func(*core.Config) error) error {
	if cfg == nil || save == nil {
		return &Error{Stage: StageInstall, PluginID: id, Op: "rollback", Err: fmt.Errorf("配置未加载")}
	}
	id = strings.TrimSpace(id)
	idx := -1
	for i, p := range cfg.Plugins {
		if p.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return &Error{Stage: StageInstall, PluginID: id, Op: "rollback", Err: fmt.Errorf("插件 %s 未安装", id)}
	}
	prev := strings.TrimSpace(cfg.Plugins[idx].Previous)
	if prev == "" {
		return &Error{Stage: StageInstall, PluginID: id, Op: "rollback", Err: fmt.Errorf("没有可回滚的版本")}
	}
	// 回滚目标必须在磁盘上且清单完整，否则拒绝切换。
	if _, err := ManifestFor(core.PluginConfig{ID: id, Version: prev}); err != nil {
		return &Error{Stage: StageInstall, PluginID: id, Version: prev, Op: "rollback",
			Err: fmt.Errorf("回滚目标不可用：%w", err)}
	}
	old := cfg.Plugins[idx]
	cfg.Plugins[idx].Version = prev
	cfg.Plugins[idx].Previous = old.Version
	if err := save(cfg); err != nil {
		cfg.Plugins[idx] = old
		return &Error{Stage: StageConfig, PluginID: id, Op: "rollback", Err: fmt.Errorf("保存配置失败：%w", err)}
	}
	return nil
}

// pruneVersions 只保留当前与上一版目录，避免磁盘无限增长（AC-9）。
// 删除失败不视为致命：Windows 文件锁可能让旧目录暂时删不掉。
func pruneVersions(id string, keep ...string) {
	keepSet := map[string]bool{}
	for _, v := range keep {
		if v = strings.TrimSpace(v); v != "" {
			keepSet[v] = true
		}
	}
	entries, err := os.ReadDir(PluginDir(id))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || keepSet[e.Name()] {
			continue
		}
		if _, err := parseSemver(e.Name()); err != nil {
			continue // .tmp / .index 等非版本目录不动
		}
		if err := os.RemoveAll(filepath.Join(PluginDir(id), e.Name())); err != nil {
			core.Logf("plugin: 清理旧版本目录失败（可下次重试）：%s: %v", e.Name(), err)
		}
	}
}

// EnabledSpecs 返回所有启用插件对应的 MCP 配置；单个插件失败不影响其他项。
func EnabledSpecs(cfg *core.Config) (specs []core.MCPServer, warnings []string) {
	if cfg == nil {
		return nil, nil
	}
	for _, p := range cfg.Plugins {
		if !p.Enabled {
			continue
		}
		spec, err := MCPSpec(p)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		specs = append(specs, spec)
	}
	return specs, warnings
}
