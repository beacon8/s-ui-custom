package sub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
	"github.com/skip2/go-qrcode"
)

// ---- data ---------------------------------------------------------------

type viewLine struct {
	Name      string       `json:"name"`
	Protocol  string       `json:"protocol"`
	Transport string       `json:"transport"`
	Security  string       `json:"security"`
	Host      string       `json:"host"`
	Port      int          `json:"port"`
	URL       string       `json:"url"`
	QR        template.URL `json:"-"`
	QRCode    string       `json:"qr"`
}

type viewMember struct {
	Name         string
	CustomerName string
	ExpiryText   string
	ExpiryKind   string
	OnlineText   string
	ViewURL      string
	SubURL       string
}

type viewApp struct {
	Name    string       `json:"name"`
	Hint    string       `json:"hint"`
	Import  template.URL `json:"import"`
	HasLink bool         `json:"hasLink"`
	Icon    string       `json:"icon"`
}

type CustomerAssets struct {
	Page   []byte
	Assets fs.FS
}

type customerMemberRow struct {
	Id           uint   `json:"id"`
	ClientId     uint   `json:"clientId"`
	Name         string `json:"name"`
	CustomerName string `json:"customerName"`
	LineCount    int    `json:"lineCount"`
	CreatedAt    int64  `json:"createdAt"`
	Expiry       int64  `json:"expiry"`
	ExpiryText   string `json:"expiryText"`
	ExpiryKind   string `json:"expiryKind"`
	SubURL       string `json:"subUrl"`
	ViewURL      string `json:"viewUrl"`
}

type customerGroupBoot struct {
	Title         string              `json:"title"`
	Subtitle      string              `json:"subtitle"`
	GroupSubURL   string              `json:"groupSubUrl"`
	GroupQR       string              `json:"groupQr"`
	MemberBaseURL string              `json:"memberBaseUrl"`
	Members       []customerMemberRow `json:"members"`
	Android       []viewApp           `json:"android"`
	IOS           []viewApp           `json:"ios"`
}

type customerMemberDetail struct {
	Id           uint       `json:"id"`
	ClientName   string     `json:"clientName"`
	CustomerName string     `json:"customerName"`
	LineCount    int        `json:"lineCount"`
	ExpiryText   string     `json:"expiryText"`
	ExpiryKind   string     `json:"expiryKind"`
	SubURL       string     `json:"subUrl"`
	SubQR        string     `json:"subQr"`
	Lines        []viewLine `json:"lines"`
}

type groupViewData struct {
	Title       string
	GroupName   string
	ClientCount int
	LineCount   int
	GroupSubURL string
	GroupQR     template.URL
	Members     []viewMember
	Android     []viewApp
	IOS         []viewApp
}

type clientViewData struct {
	Title      string
	ClientName string
	ExpiryText string
	ExpiryKind string
	OnlineText string
	SubURL     string
	SubQR      template.URL
	Lines      []viewLine
	LinesText  string
	Android    []viewApp
	IOS        []viewApp
}

type viewPage struct {
	Group  *groupViewData
	Client *clientViewData
}

// ---- helpers ------------------------------------------------------------

func subHostname(c *gin.Context) string {
	host := c.Request.Host
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(c.Request.Host)
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return host
}

func (s *SubHandler) subBase(c *gin.Context) string {
	base, err := s.SettingService.GetFinalSubURI(subHostname(c))
	if err != nil {
		return ""
	}
	return strings.TrimRight(base, "/") + "/"
}

func expiryState(expiry, now int64) (string, string) {
	if expiry <= 0 {
		return "无到期", "ok"
	}
	left := expiry - now
	if left <= 0 {
		return "已到期", "danger"
	}
	hours := (left + 3599) / 3600
	if hours <= 1 {
		if left < 3600 {
			return "不足 1 小时", "warn"
		}
		return "剩余 1 小时", "warn"
	}
	if hours <= 24 {
		return fmt.Sprintf("剩余 %d 小时", hours), "warn"
	}
	days := (left + 86399) / 86400
	if days <= 7 {
		return fmt.Sprintf("剩余 %d 天", days), "warn"
	}
	return time.Unix(expiry, 0).Format("2006-01-02 15:04"), ""
}

func qrDataURI(text string) template.URL {
	png, err := qrcode.Encode(text, qrcode.Medium, 360)
	if err != nil {
		return ""
	}
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png))
}

// lineFromURL extracts the protocol/transport/security tags customers see.
func lineFromURL(link string, index int) viewLine {
	line := viewLine{URL: link, Protocol: "LINK", Transport: "TCP", Security: "NONE"}
	if link == "" {
		return line
	}
	scheme := strings.ToLower(strings.SplitN(link, "://", 2)[0])
	name := ""
	switch scheme {
	case "vmess":
		line.Protocol = "VMess"
		payload := strings.TrimPrefix(link, "vmess://")
		if decoded, err := base64.StdEncoding.DecodeString(payload); err == nil {
			var body map[string]any
			if json.Unmarshal(decoded, &body) == nil {
				if ps, ok := body["ps"].(string); ok {
					name = ps
				}
				if add, ok := body["add"].(string); ok {
					line.Host = add
				}
				if port, ok := body["port"].(float64); ok {
					line.Port = int(port)
				}
				if netValue, ok := body["net"].(string); ok && netValue != "" {
					line.Transport = strings.ToUpper(netValue)
				}
				if tlsValue, ok := body["tls"].(string); ok && tlsValue != "" && tlsValue != "none" {
					line.Security = strings.ToUpper(tlsValue)
				}
			}
		}
	case "ss":
		line.Protocol = "Shadowsocks"
	case "socks", "socks5":
		line.Protocol = "SOCKS"
	case "http", "https":
		line.Protocol = "HTTP"
	case "hysteria2", "hy2":
		line.Protocol = "Hysteria2"
	case "hysteria":
		line.Protocol = "Hysteria"
	case "tuic":
		line.Protocol = "TUIC"
	case "anytls":
		line.Protocol = "AnyTLS"
	case "trojan":
		line.Protocol = "Trojan"
	case "vless":
		line.Protocol = "VLESS"
	default:
		line.Protocol = strings.ToUpper(scheme)
	}
	if scheme != "vmess" {
		if parsed, err := url.Parse(link); err == nil {
			query := parsed.Query()
			if line.Host == "" {
				line.Host = parsed.Hostname()
			}
			if line.Port == 0 {
				if port, err := strconv.Atoi(parsed.Port()); err == nil {
					line.Port = port
				}
			}
			if transport := query.Get("type"); transport != "" {
				line.Transport = strings.ToUpper(transport)
			}
			if security := query.Get("security"); security != "" {
				line.Security = strings.ToUpper(security)
			}
			if name == "" && parsed.Fragment != "" {
				name = parsed.Fragment
			}
		}
	}
	line.Name = strings.TrimSpace(name)
	if line.Name == "" {
		line.Name = fmt.Sprintf("线路 %d", index+1)
	}
	return line
}

func buildApps(subURL string) ([]viewApp, []viewApp) {
	encoded := url.QueryEscape(subURL)
	android := []viewApp{
		{Name: "Clash Meta / Mihomo", Hint: "打开应用后选择「导入配置」，或直接点一键导入。", Import: template.URL("clash://install-config?url=" + encoded), HasLink: true, Icon: "🤖"},
		{Name: "v2rayNG", Hint: "点击「复制订阅地址」，在应用内选择「订阅设置 → 添加订阅」并粘贴。", Icon: "🤖"},
		{Name: "Hiddify", Hint: "点击「复制订阅地址」，在应用内选择「添加配置 → 从链接导入」。", Icon: "🤖"},
	}
	ios := []viewApp{
		{Name: "Shadowrocket", Hint: "点击「复制订阅地址」，在应用中粘贴并保存，随后更新订阅。", Icon: "🍎"},
		{Name: "sing-box", Hint: "点击一键导入打开 sing-box，或复制订阅地址后在应用内添加远程配置。", Import: template.URL("sing-box://import-remote-profile?url=" + encoded), HasLink: true, Icon: "🍎"},
		{Name: "Stash", Hint: "点击一键导入打开 Stash，或复制订阅地址后在应用内添加订阅。", Import: template.URL("stash://install-config?url=" + encoded), HasLink: true, Icon: "🍎"},
	}
	return android, ios
}

func buildMemberViews(base string, members []*model.SubscriptionMember, clients []*model.Client, now int64) []viewMember {
	byClient := make(map[uint]*model.SubscriptionMember, len(members))
	for _, member := range members {
		byClient[member.ClientId] = member
	}
	out := make([]viewMember, 0, len(clients))
	for _, client := range clients {
		member := byClient[client.Id]
		if member == nil {
			continue
		}
		subURL, _ := service.MemberSubscriptionLink(base, member)
		viewURL, _ := service.MemberViewLink(base, member)
		expiryText, kind := expiryState(client.Expiry, now)
		online := "暂无记录"
		if client.OnlineAt > 0 {
			online = time.Unix(client.OnlineAt, 0).Format("2006-01-02 15:04")
		}
		out = append(out, viewMember{
			Name:         client.Name,
			CustomerName: member.CustomerName,
			ExpiryText:   expiryText,
			ExpiryKind:   kind,
			OnlineText:   online,
			ViewURL:      viewURL,
			SubURL:       subURL,
		})
	}
	return out
}

// ---- handlers -----------------------------------------------------------

func groupTitle(group *model.SubscriptionGroup) string {
	if group == nil {
		return ""
	}
	if name := strings.TrimSpace(group.CustomerName); name != "" {
		return name
	}
	return group.Name
}

func (s *SubHandler) customerBoot(c *gin.Context, batch *service.SubscriptionBatchData, linksByClient map[uint][]string) *customerGroupBoot {
	base := s.subBase(c)
	now := time.Now().Unix()
	group := batch.Group
	clients := batch.Clients
	members := batch.Members
	groupSub, _ := service.GroupSubscriptionLink(base, group)
	lineCount := 0
	rows := make([]customerMemberRow, 0, len(clients))
	byClient := make(map[uint]*model.SubscriptionMember, len(members))
	for _, member := range members {
		byClient[member.ClientId] = member
	}
	for _, client := range clients {
		member := byClient[client.Id]
		if member == nil {
			continue
		}
		count := len(linksByClient[client.Id])
		lineCount += count
		subURL, _ := service.MemberSubscriptionLink(base, member)
		viewURL, _ := service.MemberViewLink(base, member)
		expiryText, kind := expiryState(client.Expiry, now)
		rows = append(rows, customerMemberRow{
			Id: member.Id, ClientId: client.Id, Name: client.Name,
			CustomerName: member.CustomerName, LineCount: count,
			CreatedAt: client.CreatedAt, Expiry: client.Expiry,
			ExpiryText: expiryText, ExpiryKind: kind,
			SubURL: subURL, ViewURL: viewURL,
		})
	}
	android, ios := buildApps(groupSub)
	memberBase := strings.TrimRight(c.Request.URL.Path, "/") + "/member/"
	title := groupTitle(group)
	return &customerGroupBoot{
		Title:         title,
		Subtitle:      fmt.Sprintf("%d 个客户端 · %d 条线路", len(rows), lineCount),
		GroupSubURL:   groupSub,
		GroupQR:       string(qrDataURI(groupSub)),
		MemberBaseURL: memberBase,
		Members:       rows,
		Android:       android,
		IOS:           ios,
	}
}

func (s *SubHandler) renderCustomerPage(c *gin.Context, boot any) {
	if s.customer == nil || len(s.customer.Page) == 0 {
		s.renderViewError(c, 500, "客户页面资源未构建")
		return
	}
	subPath, err := s.SettingService.GetSubPath()
	if err != nil {
		subPath = "/sub/"
	}
	subPath = strings.TrimRight(subPath, "/") + "/"
	encoded, err := json.Marshal(boot)
	if err != nil {
		s.renderViewError(c, 500, "无法生成页面数据")
		return
	}
	// A JSON script element is terminated by "</script>" even inside a JSON
	// string; escaping the three HTML-significant characters keeps names and
	// URLs from breaking out of the element.
	escaped := strings.NewReplacer("<", "\\u003c", ">", "\\u003e", "&", "\\u0026").Replace(string(encoded))
	page := string(s.customer.Page)
	page = strings.Replace(page, "__CUSTOMER_BOOT__", escaped, 1)
	page = strings.Replace(page, "<head>", `<head><base href="`+subPath+`">`, 1)
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; font-src 'self' data:; connect-src 'self'; base-uri 'self'; form-action 'none'; frame-ancestors 'none'")
	c.Data(200, "text/html; charset=utf-8", []byte(page))
}

func (s *SubHandler) groupView(c *gin.Context) {
	batch, err := s.GroupSubService.loadGroupViewBatch(c.Param("subid"), c.Query("token"))
	if err != nil {
		s.renderViewError(c, 404, "订阅不存在或链接已失效")
		return
	}
	group := batch.Group
	clients := batch.Clients
	members := batch.Members
	base := s.subBase(c)
	now := time.Now().Unix()
	env := newSubscriptionRenderEnv(batch.Settings)
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	linksByClient, err := s.GroupSubService.linksByClient(batch, env, resolver)
	if err != nil {
		s.renderViewError(c, 500, "无法读取线路配置")
		return
	}
	if s.customer != nil {
		s.renderCustomerPage(c, s.customerBoot(c, batch, linksByClient))
		return
	}
	groupSub, _ := service.GroupSubscriptionLink(base, group)
	lineCount := 0
	for _, client := range clients {
		lineCount += len(linksByClient[client.Id])
	}
	android, ios := buildApps(groupSub)
	data := &groupViewData{
		Title:       "订阅中心",
		GroupName:   groupTitle(group),
		ClientCount: len(clients),
		LineCount:   lineCount,
		GroupSubURL: groupSub,
		GroupQR:     qrDataURI(groupSub),
		Members:     buildMemberViews(base, members, clients, now),
		Android:     android,
		IOS:         ios,
	}
	s.renderView(c, "group", data)
}

func (s *SubHandler) groupMemberData(c *gin.Context) {
	batch, err := s.GroupSubService.loadGroupViewBatch(c.Param("subid"), c.Query("token"))
	if err != nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	group := batch.Group
	memberID, err := strconv.ParseUint(c.Param("memberId"), 10, 64)
	if err != nil || memberID == 0 {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	var selected *model.SubscriptionMember
	for _, item := range batch.Members {
		if item.Id == uint(memberID) && item.GroupId == group.Id {
			selected = item
			break
		}
	}
	if selected == nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	var client *model.Client
	for _, item := range batch.Clients {
		if item.Id == selected.ClientId {
			client = item
			break
		}
	}
	if client == nil {
		c.JSON(404, gin.H{"error": "not found"})
		return
	}
	base := s.subBase(c)
	now := time.Now().Unix()
	subURL, _ := service.MemberSubscriptionLink(base, selected)
	env := newSubscriptionRenderEnv(batch.Settings)
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	links, err := s.GroupSubService.SubService.renderClientLinks(
		client,
		batch.LinksByClient[client.Id],
		batch.InboundsByClient[client.Id],
		resolver,
		batch.DisabledInboundTags,
		env.settings.ShowInfo,
		env.memo,
	)
	if err != nil {
		c.JSON(500, gin.H{"error": "read failed"})
		return
	}
	lines := make([]viewLine, 0, len(links))
	for i, link := range links {
		line := lineFromURL(link, i)
		line.QRCode = string(qrDataURI(link))
		lines = append(lines, line)
	}
	expiryText, kind := expiryState(client.Expiry, now)
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.JSON(200, customerMemberDetail{
		Id: selected.Id, ClientName: client.Name, CustomerName: selected.CustomerName,
		LineCount: len(lines), ExpiryText: expiryText, ExpiryKind: kind,
		SubURL: subURL, SubQR: string(qrDataURI(subURL)), Lines: lines,
	})
}

func (s *SubHandler) clientView(c *gin.Context) {
	member, err := service.LoadSubscriptionMemberForAccess(nil, c.Param("subid"), c.Query("token"))
	if err != nil || member.Revoked {
		s.renderViewError(c, 404, "订阅不存在或链接已失效")
		return
	}
	batch, err := service.LoadSubscriptionMemberBatch(database.GetDB(), member, false)
	if err != nil {
		s.renderViewError(c, 404, "订阅不存在、已被撤销或用户已禁用")
		return
	}
	client := batch.Clients[0]
	base := s.subBase(c)
	now := time.Now().Unix()
	subURL, _ := service.MemberSubscriptionLink(base, member)
	env := newSubscriptionRenderEnv(batch.Settings)
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	links, err := s.GroupSubService.SubService.renderClientLinks(
		client,
		batch.LinksByClient[client.Id],
		batch.InboundsByClient[client.Id],
		resolver,
		batch.DisabledInboundTags,
		env.settings.ShowInfo,
		env.memo,
	)
	if err != nil {
		s.renderViewError(c, 500, "无法读取线路配置")
		return
	}
	lines := make([]viewLine, 0, len(links))
	for i, link := range links {
		line := lineFromURL(link, i)
		line.QR = qrDataURI(link)
		line.QRCode = string(qrDataURI(link))
		lines = append(lines, line)
	}
	android, ios := buildApps(subURL)
	expiryText, kind := expiryState(client.Expiry, now)
	online := "暂无记录"
	if client.OnlineAt > 0 {
		online = time.Unix(client.OnlineAt, 0).Format("2006-01-02 15:04")
	}
	displayName := strings.TrimSpace(member.CustomerName)
	if displayName == "" {
		displayName = client.Name
	}
	data := &clientViewData{
		Title:      "我的订阅",
		ClientName: displayName,
		ExpiryText: expiryText,
		ExpiryKind: kind,
		OnlineText: online,
		SubURL:     subURL,
		SubQR:      qrDataURI(subURL),
		Lines:      lines,
		LinesText:  strings.Join(links, "\n"),
		Android:    android,
		IOS:        ios,
	}
	s.renderView(c, "client", data)
}

func (s *SubHandler) setViewHeaders(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
}

func (s *SubHandler) renderView(c *gin.Context, kind string, data any) {
	s.setViewHeaders(c)
	var buffer bytes.Buffer
	tmpl := groupViewTemplate
	if kind == "client" {
		tmpl = clientViewTemplate
	}
	if err := tmpl.Execute(&buffer, data); err != nil {
		c.String(500, "view render failed")
		return
	}
	c.Data(200, "text/html; charset=utf-8", buffer.Bytes())
}

func (s *SubHandler) renderViewError(c *gin.Context, status int, message string) {
	s.setViewHeaders(c)
	c.Data(status, "text/html; charset=utf-8", []byte(viewErrorHTML(message)))
}

func viewErrorHTML(message string) string {
	return `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>订阅不可用</title><style>body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#f5f6f8;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;color:#1f2329}.box{background:#fff;border-radius:16px;padding:32px 28px;box-shadow:0 8px 30px rgba(0,0,0,.06);max-width:360px;text-align:center}h1{font-size:18px;margin:0 0 8px}p{color:#646a73;font-size:14px;margin:0}</style><div class="box"><h1>订阅不可用</h1><p>` + template.HTMLEscapeString(message) + `</p></div></html>`
}

var _ = strconv.Itoa
