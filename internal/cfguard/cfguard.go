// Package cfguard 负责两件事：
//
//  1. 认出 Cloudflare 的“人机验证”拦截页（返回的不是图片/正文，而是挑战页）；
//  2. 保存用户手动过一次验证后拿到的通行证（cf_clearance 等 cookie + 当时的
//     浏览器 UA），并按域名复用给两条纯 HTTP 链路（图床解析、图片下载）。
//
// 为什么必须存 UA：Cloudflare 的 cf_clearance 与发起验证的 User-Agent 绑定，
// 拿验证窗口的 cookie 配另一个 UA 发请求照样被判无效。
package cfguard

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"viperipper/internal/l10n"
)

// DefaultUA 是两条 HTTP 链路默认使用的 UA；拿到验证窗口的真实 UA 后会被替换。
const DefaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"

// Challenge 表示服务端返回的是人机验证页而不是真实内容。
type Challenge struct {
	Host string
	URL  string
}

func (c *Challenge) Error() string {
	if c == nil {
		return ""
	}
	if c.Host == "" {
		return l10n.Tr("需要人机验证", "human verification required")
	}
	return l10n.Tr("需要人机验证（", "human verification required (") + c.Host + l10n.Tr("）", ")")
}

// Session 是某个域名下一次“已验证”的凭证。
type Session struct {
	Cookies   []*http.Cookie `json:"cookies"`
	UserAgent string         `json:"userAgent"`
	At        int64          `json:"at"` // unix 秒
}

// pendingEntry 记录“这个域名还在等验证”，以及最近一次被拦的具体链接：
// 开验证窗口要用那张图片页的地址，直接开 https://host/ 往往是个空页面，
// 用户看不到图也过不了验证。
type pendingEntry struct {
	at  time.Time
	url string
}

// Guard 保存各域名的验证凭证，并在被拦截时通知界面（带防抖）。
type Guard struct {
	mu        sync.Mutex
	sessions  map[string]*Session
	asked     map[string]time.Time    // host → 上次通知时间（防抖）
	blocked   map[string]time.Time    // host → 最近一次被拦的时间
	pending   map[string]pendingEntry // host → 还没过验证（含最近一次触发验证的链接）
	defaultUA string

	// OnNeed 在请求被拦截、且该域名近期没通知过时调用。
	OnNeed func(*Challenge)
	// OnPass 在用户完成验证、凭证落到 Guard 后调用。
	OnPass func(host string)
}

// New 创建一个空的 Guard。
func New() *Guard {
	return &Guard{
		sessions:  map[string]*Session{},
		asked:     map[string]time.Time{},
		blocked:   map[string]time.Time{},
		pending:   map[string]pendingEntry{},
		defaultUA: DefaultUA,
	}
}

// Default 是全局单例：host / pipeline 两个包直接用它，省掉层层传参。
var Default = New()

// DomainOf 取出 URL 的主机名（小写、去端口）；解析失败返回空串。
func DomainOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func normalizeDomain(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.IndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return strings.TrimPrefix(h, ".")
}

// Set 记录某域名的验证凭证。host 允许传页面主机名，cookie 里的 Domain 优先
// （Cloudflare 的 cf_clearance 通常挂在 .example.com 上，子域名也要能用）。
func (g *Guard) Set(host string, cookies []*http.Cookie, ua string) {
	host = normalizeDomain(host)
	key := host
	for _, c := range cookies {
		d := normalizeDomain(c.Domain)
		if d == "" {
			continue
		}
		if key == "" || key == d || strings.HasSuffix(host, "."+d) {
			key = d
			break
		}
	}
	if key == "" {
		return
	}
	if ua != "" {
		g.mu.Lock()
		g.defaultUA = ua
		g.mu.Unlock()
	}
	g.mu.Lock()
	g.sessions[key] = &Session{Cookies: cookies, UserAgent: ua, At: time.Now().Unix()}
	delete(g.blocked, key) // 拿到凭证，解封
	// 只把"这次真正验证过的域名"移出待验证。**不能**按后缀把 i6./i7. 一起
	// 划掉：Cloudflare 的 cf_clearance 是按主机签发的，实测过完 vipr.im 之后
	// i6.vipr.im 照样被拦（日志 15:35:55 过 vipr.im、15:35:56 i6 又被拦）。
	// 多留一个待验证域名，用户多点一次即可；少留一个就会像以前那样提示条
	// 提前消失，只能重启程序等它再弹。
	delete(g.pending, key)
	// 窗口是给 host 开的：不管 Cloudflare 把 cf_clearance 落在哪一级（有时是
	// .vipr.im），这个域名本身都算过了。少删这一条，提示条就会一直挂着。
	delete(g.pending, host)
	g.mu.Unlock()

	if g.OnPass != nil {
		g.OnPass(key)
	}
}

// sessionLocked 是 Get 的无锁版本（调用方已持有 g.mu）。
func (g *Guard) sessionLocked(host string) *Session {
	host = normalizeDomain(host)
	if host == "" {
		return nil
	}
	if s := g.sessions[host]; s != nil {
		return s
	}
	for h, s := range g.sessions {
		if h != "" && (strings.HasSuffix(host, "."+h) || host == h) {
			return s
		}
	}
	return nil
}

// Get 取某域名的凭证（域名按后缀匹配：a.example.com 能用 example.com 的）。
func (g *Guard) Get(host string) *Session {
	host = normalizeDomain(host)
	if host == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.sessions[host]; s != nil {
		return s
	}
	for h, s := range g.sessions {
		if h != "" && (strings.HasSuffix(host, "."+h) || host == h) {
			return s
		}
	}
	return nil
}

// CookiesFor 返回发往该 URL 时应带的 cookie。
func (g *Guard) CookiesFor(rawURL string) []*http.Cookie {
	s := g.Get(DomainOf(rawURL))
	if s == nil {
		return nil
	}
	return s.Cookies
}

// UserAgent 返回应使用的 UA：拿到过验证窗口的 UA 就用它，否则用默认值。
func (g *Guard) UserAgent() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.defaultUA == "" {
		return DefaultUA
	}
	return g.defaultUA
}

// Clear 丢掉某域名的凭证（例如凭证过期后再次被拦截）。
func (g *Guard) Clear(host string) {
	key := normalizeDomain(host)
	g.mu.Lock()
	delete(g.sessions, key)
	g.mu.Unlock()
}

// KnownHosts 返回当前持有凭证的域名。
func (g *Guard) KnownHosts() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, 0, len(g.sessions))
	for h := range g.sessions {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// Notify 通知界面“这个域名需要人机验证”，同一域名 20 秒内只通知一次，
// 免得一批图每条都弹。注意：防抖只挡“重复通知”，域名本身总会记进
// pending —— 提示条要按 pending 一次性列出所有还等着验证的域名。
func (g *Guard) Notify(ch *Challenge) {
	if ch == nil {
		return
	}
	host := normalizeDomain(ch.Host)
	if host == "" {
		return
	}
	g.mu.Lock()
	g.pending[host] = pendingEntry{at: time.Now(), url: ch.URL}
	recent := false
	if t, ok := g.asked[host]; ok && time.Since(t) < 20*time.Second {
		recent = true
	} else {
		g.asked[host] = time.Now()
	}
	g.mu.Unlock()
	if recent || g.OnNeed == nil {
		return
	}
	g.OnNeed(ch)
}

// pendingTTL 一个域名超过这么久没再被拦，就当它已经不需要验证了
// （用户可能另外在浏览器里过了验证，或者那批图已经放弃了）。
const pendingTTL = 10 * time.Minute

// PendingHosts 返回当前还需要人机验证的域名（按字母序）。
func (g *Guard) PendingHosts() []string {
	var out []string
	for _, c := range g.PendingTargets() {
		out = append(out, c.Host)
	}
	return out
}

// PendingTargets 返回待验证域名 + 最近一次触发验证的链接，页面按域名排序。
func (g *Guard) PendingTargets() []Challenge {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	var out []Challenge
	for h, e := range g.pending {
		if now.Sub(e.at) > pendingTTL {
			delete(g.pending, h)
			continue
		}
		out = append(out, Challenge{Host: h, URL: e.url})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// Blocked 表示这个域名刚刚（60 秒内）拦过我们，且还没有新的凭证：
// 这时不要再发请求，直接按“需要验证”处理——反复撞只会让 Cloudflare 关更久。
func (g *Guard) Blocked(rawURL string) bool {
	host := DomainOf(rawURL)
	if host == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// 已经有凭证了就不再短路：拿 cookie 直接试，真假由响应判定。
	// 以前只看 blocked 时间戳，用户过完验证后该域名的 blocked 记录还在
	// （Set 只清掉 cookie 所属的那个 key，子域名的还在），于是后续请求
	// 继续被短路成"需要验证"，提示条刚消失又被 Notify 加回来，看着就像
	// "验证完了提示条还在"。
	if g.sessionLocked(host) != nil {
		delete(g.blocked, host)
		return false
	}
	for h, t := range g.blocked {
		if h != "" && (host == h || strings.HasSuffix(host, "."+h)) {
			if time.Since(t) < 60*time.Second {
				return true
			}
			delete(g.blocked, h)
			return false
		}
	}
	return false
}

// reImageURL 判断某个网址是不是图片直链（后缀像图片）。
var reImageURL = regexp.MustCompile(`(?i)\.(jpe?g|png|gif|webp|bmp|avif)(\?|$)`)

// preferPageURL 挑一个"适合丢给浏览器打开"的地址：验证窗口是浏览器，
// 打开图片直链会被当成文件下载（有的图床还带 Content-Disposition: attachment），
// 用户看不到验证页反而多出一个下载文件。所以优先用图片页，直链只在没有
// 页面地址时才用，两者都是图片就返回空（调用方退回站点根）。
func preferPageURL(pageURL, rawURL string) string {
	if pageURL != "" && !reImageURL.MatchString(pageURL) {
		return pageURL
	}
	if rawURL != "" && !reImageURL.MatchString(rawURL) {
		return rawURL
	}
	return ""
}

// ShortCircuitFor 同 ShortCircuit，但把 pageURL 作为"界面要打开的地址"
// （直链被拦时用它的图片页）。
func ShortCircuitFor(rawURL, pageURL string) error {
	if !Default.Blocked(rawURL) {
		return nil
	}
	ch := &Challenge{Host: DomainOf(rawURL), URL: preferPageURL(pageURL, rawURL)}
	Default.Notify(ch)
	return ch
}

// DetectChallengeFor 同 DetectChallenge，但 ch.URL 用图片页地址而不是直链，
// 免得验证窗口去下载原图。
func DetectChallengeFor(rawURL, pageURL string, status int, hdr http.Header, body []byte) error {
	host := DomainOf(rawURL)
	if host == "" || !LooksLikeChallenge(status, hdr, body) {
		return nil
	}
	Default.Clear(host)
	Default.markBlocked(host)
	ch := &Challenge{Host: host, URL: preferPageURL(pageURL, rawURL)}
	Default.Notify(ch)
	return ch
}

// ShortCircuit 在“刚被拦过、还没新凭证”时直接返回 Challenge，避免再发请求。
func ShortCircuit(rawURL string) error {
	if !Default.Blocked(rawURL) {
		return nil
	}
	ch := &Challenge{Host: DomainOf(rawURL), URL: rawURL}
	Default.Notify(ch)
	return ch
}

// Check 判断一次响应是不是人机验证页；是则返回 *Challenge 并通知界面。
func DetectChallenge(rawURL string, status int, hdr http.Header, body []byte) error {
	host := DomainOf(rawURL)
	if host == "" || !LooksLikeChallenge(status, hdr, body) {
		return nil
	}
	// 上次的凭证已经不管用了：清掉，避免一直拿失效 cookie 重试
	Default.Clear(host)
	Default.markBlocked(host)
	ch := &Challenge{Host: host, URL: rawURL}
	Default.Notify(ch)
	return ch
}

func (g *Guard) markBlocked(host string) {
	host = normalizeDomain(host)
	if host == "" {
		return
	}
	g.mu.Lock()
	g.blocked[host] = time.Now()
	g.mu.Unlock()
}

// LooksLikeChallenge 按响应头 + 正文特征判断是否为 Cloudflare 拦截页。
func LooksLikeChallenge(status int, hdr http.Header, body []byte) bool {
	if hdr != nil {
		if strings.EqualFold(hdr.Get("cf-mitigated"), "challenge") {
			return true
		}
	}
	bodyHit := looksLikeChallengeBody(body)
	// Cloudflare 对脚本通常直接 403/429/503；带了 cloudflare 头就足以判定
	if status == http.StatusForbidden || status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		cf := false
		if hdr != nil {
			srv := strings.ToLower(hdr.Get("Server"))
			cf = strings.Contains(srv, "cloudflare") || hdr.Get("CF-Ray") != ""
		}
		if cf || bodyHit {
			return true
		}
	}
	// 有些挑战页用 200 + 一堆 JS 返回
	return bodyHit && status/100 == 2
}

func looksLikeChallengeBody(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	head := body
	if len(head) > 64*1024 {
		head = head[:64*1024]
	}
	s := strings.ToLower(string(head))
	for _, m := range []string{
		"__cf_chl", "cf_chl_opt", "challenge-platform", "cf-challenge",
		"just a moment...", "attention required! | cloudflare",
		"checking your browser before accessing",
	} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// Snapshot 导出凭证用于持久化。
func (g *Guard) Snapshot() []byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	raw, err := json.Marshal(g.sessions)
	if err != nil {
		return nil
	}
	return raw
}

// Restore 从持久化数据恢复凭证（进程重启后仍可复用，直到凭证过期）。
func (g *Guard) Restore(raw []byte) {
	if len(raw) == 0 {
		return
	}
	var m map[string]*Session
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	g.mu.Lock()
	for h, s := range m {
		if s != nil && len(s.Cookies) > 0 {
			g.sessions[h] = s
			if s.UserAgent != "" {
				g.defaultUA = s.UserAgent
			}
		}
	}
	g.mu.Unlock()
}
