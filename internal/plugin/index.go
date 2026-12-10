package plugin

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"win7harness/internal/core"
)

const (
	// IndexSchemaVersion 是 index.json 的结构版本。
	IndexSchemaVersion = 1
	// IndexFileName 是索引文件名。
	IndexFileName = "index.json"
	// IndexSigFileName 是索引签名文件名（SPEC-007 / ADR-013 强制签名）。
	IndexSigFileName = "index.sig.json"
	// IndexMetaFileName 是条件请求与离线标记的元数据文件。
	IndexMetaFileName = "meta.json"
	// MaxIndexBytes 防止解析超大索引。
	MaxIndexBytes = 8 << 20
	// MaxIndexSigBytes 是签名文件上限。
	MaxIndexSigBytes = 64 << 10
	// DefaultIndexTimeout 是索引请求超时（AC-3 / AC-7：≤10s）。
	DefaultIndexTimeout = 10 * time.Second
	// DefaultIndexURL 为空：官方 registry 尚未上线（ADR-009）。
	// 用户在设置里显式填写镜像/私有源后才启用市场联网，避免默认外联。
	DefaultIndexURL = ""
	// MaxMarketPackageBytes 是市场下载允许的最大插件包（与安装上限一致）。
	MaxMarketPackageBytes int64 = 64 << 20
)

const urlMax = 500

// indexKeyIDPattern 与 core 侧的规范化保持一致（不引入跨包依赖）。
var indexKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// IndexEntry 是市场索引中的一条插件记录。
type IndexEntry struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Version       string       `json:"version"`
	Description   string       `json:"description"`
	Author        string       `json:"author"`
	AuthorPubkey  string       `json:"author_pubkey,omitempty"`
	URL           string       `json:"url"`
	SHA256        string       `json:"sha256"`
	Size          int64        `json:"size"`
	Permissions   []string     `json:"permissions,omitempty"`
	Dependencies  []Dependency `json:"dependencies,omitempty"`
	MinAppVersion string       `json:"min_app_version"`
	APIVersion    int          `json:"api_version"`
	Tags          []string     `json:"tags,omitempty"`
	PublishedAt   string       `json:"published_at,omitempty"`
}

// Index 是 index.json 的结构。
type Index struct {
	SchemaVersion int
	GeneratedAt   string
	Entries       []IndexEntry
}

// IndexSignature 是 index.sig.json 的结构。
type IndexSignature struct {
	SchemaVersion int    `json:"schema_version"`
	Algo          string `json:"algo"`
	KeyID         string `json:"key_id"`
	Signature     string `json:"signature"`
}

type indexMeta struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	FetchedAt    string `json:"fetched_at"`
	Unsigned     bool   `json:"unsigned,omitempty"`
}

// ParseIndexSignature 严格解析索引签名文件。
func ParseIndexSignature(data []byte) (*IndexSignature, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("索引签名文件为空")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var sig IndexSignature
	if err := dec.Decode(&sig); err != nil {
		return nil, fmt.Errorf("索引签名解析失败：%w", err)
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("索引签名存在多余内容")
	}
	if sig.SchemaVersion != IndexSchemaVersion {
		return nil, fmt.Errorf("索引签名 schema_version=%d 不受支持", sig.SchemaVersion)
	}
	if !strings.EqualFold(strings.TrimSpace(sig.Algo), "ed25519") {
		return nil, fmt.Errorf("不支持的索引签名算法：%s", sig.Algo)
	}
	if strings.TrimSpace(sig.KeyID) == "" {
		return nil, fmt.Errorf("索引签名缺少 key_id")
	}
	return &sig, nil
}

// ParseIndex 解析索引。顶层未知字段只记录警告（AC-8）；
// 单条非法记录跳过并记录原因，不影响其他条目（AC-5）。
func ParseIndex(data []byte) (*Index, []string, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("索引为空")
	}
	if len(data) > MaxIndexBytes {
		return nil, nil, fmt.Errorf("索引超过 %d 字节", MaxIndexBytes)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, nil, fmt.Errorf("索引不是合法 JSON：%w", err)
	}
	var warnings []string
	known := map[string]bool{"schema_version": true, "generated_at": true, "entries": true}
	for k := range top {
		if !known[k] {
			warnings = append(warnings, fmt.Sprintf("索引含未知字段 %q，已忽略", k))
		}
	}
	idx := &Index{}
	if raw, ok := top["schema_version"]; ok {
		if err := json.Unmarshal(raw, &idx.SchemaVersion); err != nil {
			return nil, warnings, fmt.Errorf("schema_version 解析失败：%w", err)
		}
	}
	if idx.SchemaVersion != IndexSchemaVersion {
		return nil, warnings, fmt.Errorf("索引 schema_version=%d 不受支持（期望 %d）", idx.SchemaVersion, IndexSchemaVersion)
	}
	if raw, ok := top["generated_at"]; ok {
		_ = json.Unmarshal(raw, &idx.GeneratedAt)
	}
	rawEntries, ok := top["entries"]
	if !ok {
		warnings = append(warnings, "索引缺少 entries，按空索引处理")
		return idx, warnings, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(rawEntries, &list); err != nil {
		return nil, warnings, fmt.Errorf("entries 解析失败：%w", err)
	}
	for i, raw := range list {
		var e IndexEntry
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			warnings = append(warnings, fmt.Sprintf("索引第 %d 条字段不合法，已跳过：%v", i+1, err))
			continue
		}
		if err := validateIndexEntry(&e); err != nil {
			warnings = append(warnings, fmt.Sprintf("索引第 %d 条（%s）不合法，已跳过：%v", i+1, e.ID, err))
			continue
		}
		idx.Entries = append(idx.Entries, e)
	}
	return idx, warnings, nil
}

func validateIndexEntry(e *IndexEntry) error {
	if e == nil {
		return fmt.Errorf("条目为空")
	}
	if !idPattern.MatchString(strings.TrimSpace(e.ID)) {
		return fmt.Errorf("id 不合法：%q", e.ID)
	}
	if _, err := parseSemver(e.Version); err != nil {
		return fmt.Errorf("version：%w", err)
	}
	if err := checkText("name", e.Name, nameMax, true); err != nil {
		return err
	}
	if err := checkText("description", e.Description, descMax, true); err != nil {
		return err
	}
	if err := checkText("author", e.Author, authorMax, true); err != nil {
		return err
	}
	if u := strings.TrimSpace(e.URL); len(u) == 0 || len(u) > urlMax || !isHTTPSURL(u) {
		return fmt.Errorf("url 必须是 https:// 地址")
	}
	sum := strings.TrimSpace(e.SHA256)
	if len(sum) != 64 {
		return fmt.Errorf("sha256 必须是 64 位十六进制")
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return fmt.Errorf("sha256 必须是十六进制：%w", err)
	}
	if e.Size <= 0 || e.Size > MaxMarketPackageBytes {
		return fmt.Errorf("size 超出允许范围（1..%d）", MaxMarketPackageBytes)
	}
	if len(e.Permissions) > permissionsMax {
		return fmt.Errorf("权限超过 %d 项", permissionsMax)
	}
	seen := map[string]bool{}
	for _, p := range e.Permissions {
		if !permissionSet[p] {
			return fmt.Errorf("未知权限：%q", p)
		}
		if seen[p] {
			return fmt.Errorf("权限重复：%q", p)
		}
		seen[p] = true
	}
	if len(e.Dependencies) > depsMax {
		return fmt.Errorf("依赖超过 %d 项", depsMax)
	}
	for _, d := range e.Dependencies {
		if !idPattern.MatchString(strings.TrimSpace(d.ID)) {
			return fmt.Errorf("依赖 id 不合法：%q", d.ID)
		}
		if !isValidRange(d.Version) {
			return fmt.Errorf("依赖 %s 的版本范围不合法：%q", d.ID, d.Version)
		}
	}
	if _, err := parseSemver(e.MinAppVersion); err != nil {
		return fmt.Errorf("min_app_version：%w", err)
	}
	if e.APIVersion != APIVersion {
		return fmt.Errorf("api_version=%d 不受支持（期望 %d）", e.APIVersion, APIVersion)
	}
	if len(e.Tags) > tagCountMax {
		return fmt.Errorf("tags 超过 %d 个", tagCountMax)
	}
	for _, t := range e.Tags {
		if strings.TrimSpace(t) == "" || len([]rune(t)) > tagLenMax {
			return fmt.Errorf("tag 不合法：%q", t)
		}
	}
	if pk := strings.TrimSpace(e.AuthorPubkey); pk != "" {
		b, err := base64.StdEncoding.DecodeString(pk)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return fmt.Errorf("author_pubkey 必须是 base64 编码的 32 字节公钥")
		}
	}
	if ts := strings.TrimSpace(e.PublishedAt); ts != "" {
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			return fmt.Errorf("published_at 必须是 RFC3339 时间")
		}
	}
	return nil
}

func isHTTPSURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != ""
}

// SelectEntry 在同一 ID 的条目中按 SemVer 选出满足约束的最高版本（AC-6）。
// 索引条目顺序不影响结果。
func SelectEntry(idx *Index, id, constraint string) (*IndexEntry, bool) {
	if idx == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	var best *IndexEntry
	var bestV semver
	for i := range idx.Entries {
		e := &idx.Entries[i]
		if e.ID != id {
			continue
		}
		if constraint != "" && constraint != "*" && !matchesRange(e.Version, constraint) {
			continue
		}
		v, err := parseSemver(e.Version)
		if err != nil {
			continue
		}
		if best == nil || compareSemver(v, bestV) > 0 {
			best = e
			bestV = v
		}
	}
	return best, best != nil
}

// VerifyIndexSignature 校验索引的 Ed25519 签名（AC-11）。
// keys 是 key_id → 32 字节公钥；未知 key_id 一律拒绝。
func VerifyIndexSignature(index []byte, sig *IndexSignature, keys map[string][]byte) error {
	if sig == nil {
		return fmt.Errorf("索引缺少签名文件（%s）", IndexSigFileName)
	}
	pub, ok := keys[strings.TrimSpace(sig.KeyID)]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("未知索引签名 key_id：%s", sig.KeyID)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sig.Signature))
	if err != nil || len(raw) != ed25519.SignatureSize {
		return fmt.Errorf("索引签名值格式非法")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), index, raw) {
		return fmt.Errorf("索引签名校验失败")
	}
	return nil
}

// ValidateIndexKey 校验用户显式导入的索引公钥（Q4）。
func ValidateIndexKey(keyID, pubkey string) error {
	keyID = strings.TrimSpace(keyID)
	pubkey = strings.TrimSpace(pubkey)
	if !indexKeyIDPattern.MatchString(keyID) {
		return fmt.Errorf("key_id 不合法：%q", keyID)
	}
	raw, err := base64.StdEncoding.DecodeString(pubkey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return fmt.Errorf("公钥必须是 base64 编码的 32 字节 Ed25519 公钥")
	}
	return nil
}

// IndexKeyring 合并内置官方公钥与用户显式导入的私有源公钥。
func IndexKeyring(cfg *core.Config) (map[string][]byte, []string) {
	keys := map[string][]byte{}
	var warnings []string
	// 官方 registry 尚未上线（ADR-009），内置公钥表为空；
	// 上线后在此按 key_id 注入公钥即可，无需改调用方。
	for id, b64 := range officialIndexKeys {
		pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil || len(pub) != ed25519.PublicKeySize {
			warnings = append(warnings, fmt.Sprintf("内置索引公钥 %s 无效", id))
			continue
		}
		keys[id] = pub
	}
	if cfg != nil {
		for _, k := range cfg.PluginIndexKeys {
			id := strings.TrimSpace(k.KeyID)
			pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k.Pubkey))
			if id == "" || err != nil || len(pub) != ed25519.PublicKeySize {
				warnings = append(warnings, "已忽略一个格式不正确的私有索引公钥")
				continue
			}
			keys[id] = pub
		}
	}
	return keys, warnings
}

// officialIndexKeys 是内置官方 registry 公钥（key_id → base64 原始 32 字节）。
var officialIndexKeys = map[string]string{}

// IndexFetchOptions 控制一次索引拉取。
type IndexFetchOptions struct {
	URL           string
	Client        *http.Client
	Timeout       time.Duration
	AllowHTTP     bool // 仅测试用；正式路径必须 https
	Keys          map[string][]byte
	AllowUnsigned bool // 开发模式：放行未签名索引，并在 UI 标记“未验证来源”
	CacheDir      string
	Now           func() time.Time
}

// IndexFetchResult 是一次拉取的结果；Stale 表示用的是过期缓存。
type IndexFetchResult struct {
	Index     *Index
	URL       string
	Cached    bool
	Stale     bool
	Unsigned  bool
	FetchedAt time.Time
	Warnings  []string
}

// FetchIndex 拉取并缓存市场索引（SPEC-007）。
//   - 首次成功写 index.json / index.sig.json / meta.json（AC-1）；
//   - 后续带 If-None-Match / If-Modified-Since，304 复用缓存（AC-2）；
//   - 超时/网络失败返回上次缓存并标记过期，无缓存才报错（AC-3/AC-4）。
func FetchIndex(ctx context.Context, opts IndexFetchOptions) (*IndexFetchResult, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("未配置市场索引地址")}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(opts.AllowHTTP && u.Scheme == "http")) {
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("索引地址不合法：%s", RedactURL(rawURL))}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultIndexTimeout
	}
	client := opts.Client
	if client == nil {
		client = core.NetworkHTTPClient(opts.Timeout)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	cacheDir := strings.TrimSpace(opts.CacheDir)
	if cacheDir == "" {
		cacheDir = IndexDir()
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, &Error{Stage: StageConfig, Op: "index", Err: fmt.Errorf("创建索引缓存目录失败：%w", err)}
	}

	cacheIdx, cacheSig, meta, cacheOK := readIndexCache(cacheDir)

	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &Error{Stage: StageDownload, Op: "index", Err: err}
	}
	req.Header.Set("Accept", "application/json")
	if cacheOK && meta != nil {
		if meta.ETag != "" {
			req.Header.Set("If-None-Match", meta.ETag)
		}
		if meta.LastModified != "" {
			req.Header.Set("If-Modified-Since", meta.LastModified)
		}
	}
	start := now()
	resp, err := client.Do(req)
	if err != nil {
		if cacheOK {
			return cachedResult(cacheIdx, cacheSig, meta, opts, true, fmt.Sprintf("索引请求失败：%v", err))
		}
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("索引请求失败：%v", RedactSecrets(err.Error()))}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		if !cacheOK {
			return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("服务器返回 304 但没有本地缓存")}
		}
		meta.FetchedAt = now().UTC().Format(time.RFC3339)
		_ = writeIndexMeta(cacheDir, meta)
		return cachedResult(cacheIdx, cacheSig, meta, opts, false, "")
	}
	if resp.StatusCode != http.StatusOK {
		if cacheOK {
			return cachedResult(cacheIdx, cacheSig, meta, opts, true,
				fmt.Sprintf("索引请求返回 HTTP %d", resp.StatusCode))
		}
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("索引请求返回 HTTP %d", resp.StatusCode)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxIndexBytes+1))
	if err != nil {
		if cacheOK {
			return cachedResult(cacheIdx, cacheSig, meta, opts, true, fmt.Sprintf("读取索引失败：%v", err))
		}
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("读取索引失败：%w", err)}
	}
	if len(body) > MaxIndexBytes {
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("索引超过 %d 字节", MaxIndexBytes)}
	}

	sigData, sigErr := fetchIndexSignature(ctx, client, u)
	var unsigned bool
	if sigErr != nil {
		if !opts.AllowUnsigned {
			if cacheOK {
				return cachedResult(cacheIdx, cacheSig, meta, opts, true, sigErr.Error())
			}
			return nil, &Error{Stage: StageVerify, Op: "index", Err: sigErr}
		}
		unsigned = true
	} else if sig, perr := ParseIndexSignature(sigData); perr != nil {
		if !opts.AllowUnsigned {
			if cacheOK {
				return cachedResult(cacheIdx, cacheSig, meta, opts, true, perr.Error())
			}
			return nil, &Error{Stage: StageVerify, Op: "index", Err: perr}
		}
		unsigned = true
	} else if verr := VerifyIndexSignature(body, sig, opts.Keys); verr != nil {
		if !opts.AllowUnsigned {
			if cacheOK {
				return cachedResult(cacheIdx, cacheSig, meta, opts, true, verr.Error())
			}
			return nil, &Error{Stage: StageVerify, Op: "index", Err: verr}
		}
		unsigned = true
	}

	idx, warnings, perr := ParseIndex(body)
	if perr != nil {
		if cacheOK {
			return cachedResult(cacheIdx, cacheSig, meta, opts, true, perr.Error())
		}
		return nil, &Error{Stage: StageVerify, Op: "index", Err: perr}
	}

	newMeta := &indexMeta{
		URL:          redactedURLForCache(rawURL),
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		FetchedAt:    now().UTC().Format(time.RFC3339),
		Unsigned:     unsigned,
	}
	if err := writeIndexCache(cacheDir, body, sigData, newMeta); err != nil {
		// 缓存写失败不影响本次使用，但要让用户知道下次可能仍要联网。
		warnings = append(warnings, "索引缓存写入失败："+err.Error())
	}
	core.Logf("plugin: 索引 %s 已更新：%d 条，耗时 %s",
		indexHostPath(u), len(idx.Entries), time.Since(start).Round(time.Millisecond))
	return &IndexFetchResult{
		Index: idx, URL: RedactURL(rawURL), Unsigned: unsigned,
		FetchedAt: now(), Warnings: warnings,
	}, nil
}

func fetchIndexSignature(ctx context.Context, client *http.Client, indexURL *url.URL) ([]byte, error) {
	sigURL := *indexURL
	dir := filepath.ToSlash(filepath.Dir(indexURL.Path))
	if dir == "." || dir == "/" {
		dir = ""
	}
	sigURL.Path = strings.TrimSuffix(dir, "/") + "/" + IndexSigFileName
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sigURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("索引签名请求失败：%w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("索引签名请求失败：%v", RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("索引签名缺失（HTTP %d）", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxIndexSigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取索引签名失败：%w", err)
	}
	if len(data) > MaxIndexSigBytes {
		return nil, fmt.Errorf("索引签名超过 %d 字节", MaxIndexSigBytes)
	}
	return data, nil
}

func cachedResult(idxData, sigData []byte, meta *indexMeta,
	opts IndexFetchOptions, stale bool, reason string) (*IndexFetchResult, error) {
	if len(idxData) == 0 {
		return nil, &Error{Stage: StageDownload, Op: "index", Err: fmt.Errorf("%s", reason)}
	}
	unsigned := meta != nil && meta.Unsigned
	if len(sigData) > 0 {
		sig, perr := ParseIndexSignature(sigData)
		if perr == nil {
			if verr := VerifyIndexSignature(idxData, sig, opts.Keys); verr != nil {
				if !opts.AllowUnsigned {
					return nil, &Error{Stage: StageVerify, Op: "index", Err: fmt.Errorf("缓存索引验签失败：%w", verr)}
				}
				unsigned = true
			}
		} else if !opts.AllowUnsigned {
			return nil, &Error{Stage: StageVerify, Op: "index", Err: perr}
		}
	} else if !opts.AllowUnsigned && !unsigned {
		return nil, &Error{Stage: StageVerify, Op: "index", Err: fmt.Errorf("缓存索引缺少签名")}
	}
	idx, warnings, perr := ParseIndex(idxData)
	if perr != nil {
		return nil, &Error{Stage: StageVerify, Op: "index", Err: fmt.Errorf("缓存索引无法解析：%w", perr)}
	}
	if reason != "" {
		warnings = append(warnings, reason+"；使用上次缓存的索引")
	}
	res := &IndexFetchResult{
		Index: idx, Cached: true, Stale: stale, Unsigned: unsigned,
		Warnings: warnings,
	}
	if meta != nil {
		if t, err := time.Parse(time.RFC3339, meta.FetchedAt); err == nil {
			res.FetchedAt = t
		}
	}
	return res, nil
}

func readIndexCache(dir string) ([]byte, []byte, *indexMeta, bool) {
	idxData, err := os.ReadFile(filepath.Join(dir, IndexFileName))
	if err != nil {
		return nil, nil, nil, false
	}
	sigData, _ := os.ReadFile(filepath.Join(dir, IndexSigFileName))
	var meta indexMeta
	if raw, err := os.ReadFile(filepath.Join(dir, IndexMetaFileName)); err == nil {
		if json.Unmarshal(raw, &meta) != nil {
			// 元数据损坏：删除后按无缓存处理，下次重新拉取。
			_ = os.Remove(filepath.Join(dir, IndexMetaFileName))
			return nil, nil, nil, false
		}
	} else {
		return nil, nil, nil, false
	}
	return idxData, sigData, &meta, true
}

func writeIndexCache(dir string, index, sig []byte, meta *indexMeta) error {
	if err := writeFileAtomic(filepath.Join(dir, IndexFileName), index); err != nil {
		return err
	}
	if len(sig) > 0 {
		if err := writeFileAtomic(filepath.Join(dir, IndexSigFileName), sig); err != nil {
			return err
		}
	}
	return writeIndexMeta(dir, meta)
}

func writeIndexMeta(dir string, meta *indexMeta) error {
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, IndexMetaFileName), raw)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// redactedURLForCache 去掉 query，避免把私有 token 写进 meta.json。
func redactedURLForCache(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	u.User = nil
	return u.String()
}

func indexHostPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Host + u.Path
}
