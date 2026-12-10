//go:build windows

package webchat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"win7harness/internal/core"
	"win7harness/internal/plugin"
)

// pluginErrInfo 是市场页展示的最近一次插件错误（SPEC-012 AC-5）。
type pluginErrInfo struct {
	Stage   string `json:"stage"`
	Message string `json:"message"`
	At      string `json:"at"`
}

func (b *Backend) recordPluginError(id string, err error) {
	if err == nil {
		return
	}
	stage := ""
	var pe *plugin.Error
	if errors.As(err, &pe) {
		stage = string(pe.Stage)
	}
	b.pluginErrMu.Lock()
	if b.pluginErrs == nil {
		b.pluginErrs = map[string]pluginErrInfo{}
	}
	b.pluginErrs[strings.TrimSpace(id)] = pluginErrInfo{
		Stage:   stage,
		Message: plugin.RedactSecrets(err.Error()),
		At:      time.Now().Format("01-02 15:04"),
	}
	b.pluginErrMu.Unlock()
}

func (b *Backend) pluginError(id string) (pluginErrInfo, bool) {
	b.pluginErrMu.Lock()
	defer b.pluginErrMu.Unlock()
	e, ok := b.pluginErrs[id]
	return e, ok
}

func (b *Backend) saveConfigOnly(c *core.Config) error { return c.Save() }

func (b *Backend) marketHTTPClient() *http.Client {
	if b.marketClient != nil {
		return b.marketClient
	}
	return core.NetworkHTTPClient(2 * time.Minute)
}

// marketFetchOpts 统一索引请求的客户端与放行开关，测试可注入 TLS 客户端。
func (b *Backend) marketFetchOpts(rawURL string) plugin.IndexFetchOptions {
	opts := plugin.IndexFetchOptions{
		URL:           rawURL,
		Timeout:       plugin.DefaultIndexTimeout,
		AllowUnsigned: b.cfg.PluginDevAllowUnsignedIndex,
		AllowHTTP:     b.marketAllowHTTP,
	}
	keys, _ := plugin.IndexKeyring(b.cfg)
	opts.Keys = keys
	if b.marketClient != nil {
		opts.Client = b.marketClient
	} else {
		opts.Client = core.NetworkHTTPClient(plugin.DefaultIndexTimeout)
	}
	return opts
}

// pluginMarket 加载市场视图。不自动联网：只有设置页按钮触发（SPEC-007 AC-9）。
func (b *Backend) pluginMarket() (map[string]interface{}, error) {
	if b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	rawURL := strings.TrimSpace(b.cfg.PluginIndexURL)
	view := map[string]interface{}{
		"configured":    rawURL != "",
		"index_url":     rawURL,
		"dev_unsigned":  b.cfg.PluginDevAllowUnsignedIndex,
		"entries":       []map[string]interface{}{},
		"warnings":      []string{},
		"updates":       []map[string]interface{}{},
		"plugin_errors": map[string]pluginErrInfo{},
	}
	b.pluginErrMu.Lock()
	if len(b.pluginErrs) > 0 {
		errs := make(map[string]pluginErrInfo, len(b.pluginErrs))
		for k, v := range b.pluginErrs {
			errs[k] = v
		}
		view["plugin_errors"] = errs
	}
	b.pluginErrMu.Unlock()
	if rawURL == "" {
		return view, nil
	}

	_, keyWarnings := plugin.IndexKeyring(b.cfg)
	res, err := plugin.FetchIndex(context.Background(), b.marketFetchOpts(rawURL))
	if err != nil {
		// AC-4/AC-6：索引不可达时把错误交给 UI 展示重试，不阻塞其他页面。
		view["error"] = plugin.RedactSecrets(err.Error())
		return view, nil
	}
	view["stale"] = res.Stale
	view["unsigned"] = res.Unsigned
	view["fetched_at"] = res.FetchedAt.Format("01-02 15:04")
	warnings := append(keyWarnings, res.Warnings...)
	view["warnings"] = warnings

	installed := map[string]core.PluginConfig{}
	for _, rec := range b.cfg.Plugins {
		installed[rec.ID] = rec
	}
	entries := make([]map[string]interface{}, 0, len(res.Index.Entries))
	updates := make([]map[string]interface{}, 0)
	for i := range res.Index.Entries {
		e := res.Index.Entries[i]
		compatible := plugin.EntryCompatible(&e)
		deps := make([]string, 0, len(e.Dependencies))
		for _, d := range e.Dependencies {
			deps = append(deps, d.ID+" "+d.Version)
		}
		item := map[string]interface{}{
			"id": e.ID, "name": e.Name, "version": e.Version, "desc": e.Description,
			"author": e.Author, "permissions": e.Permissions,
			"permission_summary": plugin.PermissionSummary(e.Permissions),
			"dependencies":       deps, "size": e.Size, "url": plugin.RedactURL(e.URL),
			"compatible": compatible, "verified_author": strings.TrimSpace(e.AuthorPubkey) != "",
			"installed_version": "", "update_available": false,
		}
		if rec, ok := installed[e.ID]; ok {
			item["installed_version"] = rec.Version
			if cmp, err := plugin.CompareVersions(e.Version, rec.Version); err == nil && cmp > 0 {
				item["update_available"] = compatible
				updates = append(updates, map[string]interface{}{
					"id": e.ID, "current": rec.Version, "latest": e.Version, "compatible": compatible,
				})
			}
		}
		entries = append(entries, item)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i]["id"].(string) < entries[j]["id"].(string) })
	view["entries"] = entries
	view["updates"] = updates
	return view, nil
}

// loadMarketIndex 返回已验签的索引；市场安装/更新共用。
func (b *Backend) loadMarketIndex() (*plugin.Index, error) {
	res, err := plugin.FetchIndex(context.Background(),
		b.marketFetchOpts(strings.TrimSpace(b.cfg.PluginIndexURL)))
	if err != nil {
		return nil, err
	}
	return res.Index, nil
}

// installPluginFromMarket 下载并安装/升级市场插件（SPEC-008）。
func (b *Backend) installPluginFromMarket(id string) (map[string]interface{}, error) {
	if b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	id = strings.TrimSpace(id)
	idx, err := b.loadMarketIndex()
	if err != nil {
		b.recordPluginError(id, err)
		return nil, err
	}
	entry, ok := plugin.SelectEntry(idx, id, "")
	if !ok {
		return nil, fmt.Errorf("市场索引中没有插件 %s", id)
	}
	if !plugin.EntryCompatible(entry) {
		err := fmt.Errorf("插件 %s 需要更高版本的 WIN7 Harness 或 api_version", id)
		b.recordPluginError(id, err)
		return nil, err
	}
	rec, installed := plugin.Find(b.cfg, id)
	if installed {
		// 升级会替换运行中的版本，必须等任务结束（SPEC-011 AC-8）。
		if err := b.pluginBusyError("upgrade"); err != nil {
			b.recordPluginError(id, err)
			return nil, err
		}
		if cmp, _ := plugin.CompareVersions(entry.Version, rec.Version); cmp <= 0 {
			return nil, fmt.Errorf("插件 %s 已是最新版本 %s", id, rec.Version)
		}
		if err := plugin.CheckUpgradeDependents(b.cfg, id, entry.Version); err != nil {
			b.recordPluginError(id, err)
			return nil, err
		}
	}

	zipPath, err := b.downloadMarketPackage(entry)
	if err != nil {
		b.recordPluginError(id, err)
		return nil, err
	}
	defer func() { _ = os.Remove(zipPath) }()

	opts := plugin.InstallOptions{
		Source:           "registry",
		ExpectedSHA256:   entry.SHA256,
		ExpectedPubkey:   strings.TrimSpace(entry.AuthorPubkey),
		RequireSignature: true,
		Index:            idx,
	}
	err = plugin.RecoverToError(plugin.StageInstall, id, entry.Version, "market", func() error {
		var e error
		if installed {
			_, e = plugin.Upgrade(zipPath, opts, b.cfg, b.saveConfigOnly)
		} else {
			_, e = plugin.InstallLocalWithOptions(zipPath, opts, b.cfg, b.saveConfigOnly)
		}
		return e
	})
	if err != nil {
		b.recordPluginError(id, err)
		plugin.LogError(err)
		return nil, err
	}
	core.PublishConfig(b.cfg)
	action := "安装"
	if installed {
		action = "升级"
	}
	core.Logf("webchat: 市场%s插件 %s %s", action, id, entry.Version)
	if installed {
		// 只有升级会替换正在使用的版本；新安装默认禁用，不需要重连 MCP。
		b.bootMCP(true)
		b.restartActiveEngine()
	}
	return b.pluginView(), nil
}

func (b *Backend) downloadMarketPackage(e *plugin.IndexEntry) (string, error) {
	u, err := url.Parse(strings.TrimSpace(e.URL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", &plugin.Error{Stage: plugin.StageDownload, PluginID: e.ID, Version: e.Version,
			Op: "download", Err: fmt.Errorf("插件下载地址必须是 https://")}
	}
	if err := plugin.EnsureDirs(); err != nil {
		return "", &plugin.Error{Stage: plugin.StageConfig, PluginID: e.ID, Err: err}
	}
	f, err := os.CreateTemp(plugin.TmpDir(), "market-"+e.ID+"-*.zip")
	if err != nil {
		return "", &plugin.Error{Stage: plugin.StageDownload, PluginID: e.ID, Err: fmt.Errorf("创建临时文件失败：%w", err)}
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", &plugin.Error{Stage: plugin.StageDownload, PluginID: e.ID, Version: e.Version, Op: "download", Err: err}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.URL, nil)
	if err != nil {
		return fail(err)
	}
	resp, err := b.marketHTTPClient().Do(req)
	if err != nil {
		return fail(fmt.Errorf("下载失败：%v", plugin.RedactSecrets(err.Error())))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("下载失败：HTTP %d", resp.StatusCode))
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, plugin.MaxMarketPackageBytes+1))
	if cerr := f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(name)
		return "", &plugin.Error{Stage: plugin.StageDownload, PluginID: e.ID, Version: e.Version, Op: "download", Err: fmt.Errorf("下载中断：%w", err)}
	}
	if n > plugin.MaxMarketPackageBytes {
		_ = os.Remove(name)
		return "", &plugin.Error{Stage: plugin.StageDownload, PluginID: e.ID, Version: e.Version, Op: "download",
			Err: fmt.Errorf("插件包超过 %d MB", plugin.MaxMarketPackageBytes>>20)}
	}
	if e.Size > 0 && n != e.Size {
		_ = os.Remove(name)
		return "", &plugin.Error{Stage: plugin.StageVerify, PluginID: e.ID, Version: e.Version, Op: "download",
			Err: fmt.Errorf("下载大小与索引不一致（索引 %d，实际 %d）", e.Size, n)}
	}
	return name, nil
}

// pluginSetIndex 保存索引地址与私有源公钥；空地址表示恢复“未配置”默认。
func (b *Backend) pluginSetIndex(rawURL, keyID, pubkey string) (map[string]interface{}, error) {
	if b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
			return nil, fmt.Errorf("索引地址必须是 https:// URL")
		}
	}
	oldURL := b.cfg.PluginIndexURL
	oldKeys := append([]core.PluginIndexKey(nil), b.cfg.PluginIndexKeys...)
	rollback := func() {
		b.cfg.PluginIndexURL = oldURL
		b.cfg.PluginIndexKeys = oldKeys
	}
	if keyID = strings.TrimSpace(keyID); keyID != "" || strings.TrimSpace(pubkey) != "" {
		if err := plugin.ValidateIndexKey(keyID, pubkey); err != nil {
			return nil, err
		}
		keys := make([]core.PluginIndexKey, 0, len(b.cfg.PluginIndexKeys)+1)
		replaced := false
		for _, k := range b.cfg.PluginIndexKeys {
			if k.KeyID == keyID {
				k.Pubkey = strings.TrimSpace(pubkey)
				replaced = true
			}
			keys = append(keys, k)
		}
		if !replaced {
			keys = append(keys, core.PluginIndexKey{KeyID: keyID, Pubkey: strings.TrimSpace(pubkey)})
		}
		b.cfg.PluginIndexKeys = keys
	}
	b.cfg.PluginIndexURL = rawURL
	if err := b.cfg.Save(); err != nil {
		rollback()
		return nil, fmt.Errorf("保存索引设置失败：%w", err)
	}
	core.PublishConfig(b.cfg)
	core.Logf("webchat: 索引设置已更新（%s）", plugin.RedactURL(rawURL))
	return map[string]interface{}{
		"ok": true, "index_url": rawURL,
		"keys": len(b.cfg.PluginIndexKeys),
	}, nil
}

// rollbackPlugin 回滚到上一版本；运行中拒绝（SPEC-011）。
func (b *Backend) rollbackPlugin(id string) (map[string]interface{}, error) {
	if b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	id = strings.TrimSpace(id)
	if err := b.pluginBusyError("rollback"); err != nil {
		b.recordPluginError(id, err)
		return nil, err
	}
	if err := plugin.Rollback(b.cfg, id, b.saveConfigOnly); err != nil {
		b.recordPluginError(id, err)
		return nil, err
	}
	core.PublishConfig(b.cfg)
	core.Logf("webchat: 插件已回滚 %s", id)
	b.bootMCP(true)
	b.restartActiveEngine()
	return b.pluginView(), nil
}

// pluginCheckUpdates 强制刷新索引后返回更新列表（用户点击才联网）。
func (b *Backend) pluginCheckUpdates() (map[string]interface{}, error) {
	return b.pluginMarket()
}
