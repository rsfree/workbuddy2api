package upstream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// dnsDialTimeout 单台 DNS 服务器的建连上限（多台依次尝试）。
const dnsDialTimeout = 5 * time.Second

// NewDNSDialer 构造使用指定 DNS 服务器的出站拨号器（空 = 系统解析器）。
// Android 没有 /etc/resolv.conf：Go 解析器会退回 [::1]:53 导致所有域名解析失败，
// 传真实 DNS（223.5.5.5 / 119.29.29.29）即绕开。
func NewDNSDialer(servers []string) *net.Dialer {
	d := newDialer()
	if len(servers) > 0 {
		d.Resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dd := net.Dialer{Timeout: dnsDialTimeout}
			var lastErr error
			for _, s := range servers {
				addr := s
				if _, _, err := net.SplitHostPort(addr); err != nil {
					addr = net.JoinHostPort(s, "53")
				}
				c, err := dd.DialContext(ctx, network, addr)
				if err == nil {
					return c, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("dns: 未配置服务器")
			}
			return nil, lastErr
		}}
	}
	return d
}

// SetDNSDialer 把拨号器换到已有的 http.Client 上（只覆盖 Transport.DialContext）。
//
// 同时保存到 c.dnsDialer：出口专属 Transport 是**按需**创建的（见
// newEgressTransport），不在下面的固定三个 client 里，必须从这里继承才能
// 让 dns_servers 对出口请求同样生效（否则生产全量请求都绕过了该配置）。
func (c *Client) SetDNSDialer(d *net.Dialer) {
	if d == nil {
		return
	}
	c.dnsDialer.Store(d)
	for _, cl := range []*http.Client{c.HTTP, c.ChatHTTP, c.ImageHTTP} {
		if cl == nil {
			continue
		}
		if t, ok := cl.Transport.(*http.Transport); ok {
			t.DialContext = d.DialContext
		}
	}
}
