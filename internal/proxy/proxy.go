package proxy

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
)

// Func returns a http.Proxy function that honours environment variables
// first and then the Windows system proxy (WinINET settings). The WebView2
// frontend automatically uses the system proxy — without this the Go
// backend would bypass it and time out on blocked hosts.
var mu sync.Mutex
var manual *url.URL

// SetManual sets an explicit proxy ("host:port", empty disables). It wins
// over everything — useful when a local proxy client runs without the
// system-proxy toggle enabled.
func SetManual(addr string) {
	mu.Lock()
	defer mu.Unlock()
	if strings.TrimSpace(addr) == "" {
		manual = nil
		return
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	manual, _ = url.Parse(addr)
}

func Func() func(*http.Request) (*url.URL, error) {
	sys := systemProxyURL()
	return func(req *http.Request) (*url.URL, error) {
		mu.Lock()
		m := manual
		mu.Unlock()
		if m != nil {
			return m, nil
		}
		if u, err := http.ProxyFromEnvironment(req); err == nil && u != nil && envProxyUsable(u) {
			return u, nil
		}
		return sys, nil
	}
}

// Snapshot captures the proxy configuration as of the call — the manual
// proxy if it is set at this moment (frozen), with the environment/system
// proxy resolved dynamically — so a long-running download job is immune to
// later SetManual switches (proxy toggle flipped mid-download).
func Snapshot() func(*http.Request) (*url.URL, error) {
	mu.Lock()
	m := manual
	mu.Unlock()
	sys := systemProxyURL()
	return func(req *http.Request) (*url.URL, error) {
		if m != nil {
			return m, nil
		}
		if u, err := http.ProxyFromEnvironment(req); err == nil && u != nil && envProxyUsable(u) {
			return u, nil
		}
		return sys, nil
	}
}

// envProxyUsable 处理"环境变量里留着一个已经没人监听的本地代理"这种坑：
// 换客户端、卸载、改端口之后 HTTP_PROXY 往往还指着旧端口（实测这台机器
// 上的 HTTP_PROXY 指向 127.0.0.1:10842，而没有任何进程监听它），
// 于是程序把所有请求都打到死端口上，报清一色 connectex: refused。
// 只对 127.0.0.1 / localhost / ::1 做一次带超时的 TCP 探测（结果缓存
// 15 秒），连不上就当没设代理；远程代理不做探测，避免额外连接和延迟。
var (
	aliveMu    sync.Mutex
	aliveCache = map[string]aliveEntry{}
)

type aliveEntry struct {
	ok bool
	at time.Time
}

const (
	aliveTTL     = 15 * time.Second
	aliveTimeout = 300 * time.Millisecond
)

func envProxyUsable(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
		return true // 远程代理由调用方承担失败风险，这里不探测
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)

	aliveMu.Lock()
	defer aliveMu.Unlock()
	if e, ok := aliveCache[addr]; ok && time.Since(e.at) < aliveTTL {
		return e.ok
	}
	conn, err := net.DialTimeout("tcp", addr, aliveTimeout)
	ok := err == nil && conn != nil
	if conn != nil {
		conn.Close()
	}
	aliveCache[addr] = aliveEntry{ok: ok, at: time.Now()}
	return ok
}

func systemProxyURL() *url.URL {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enable == 0 {
		return nil
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil || server == "" {
		return nil
	}
	// ProxyServer may be "host:port" or protocol-scoped "http=host:port;https=..."
	if !strings.Contains(server, "=") {
		return parseProxy(server)
	}
	for _, part := range strings.Split(server, ";") {
		if strings.HasPrefix(strings.ToLower(part), "http=") {
			return parseProxy(strings.TrimPrefix(part, "http="))
		}
	}
	return nil
}

func parseProxy(server string) *url.URL {
	if server == "" {
		return nil
	}
	if !strings.Contains(server, "://") {
		server = "http://" + server
	}
	u, err := url.Parse(server)
	if err != nil {
		return nil
	}
	return u
}
