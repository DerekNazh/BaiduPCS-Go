package pcscommand

import (
	"fmt"
	"sort"
	"strings"
)

// 登录来源策略层
//
// 所有登录方式最终都产出同一组凭证(BDUSS/PTOKEN/STOKEN/Cookies), 差别只在
// "凭证从哪来"。这里把差异收敛成 LoginProvider 接口, 主干只按名字选策略,
// 新增一种登录方式只需注册一个 provider, 不再往 main.go 里堆 if/else。

// Credentials 统一的登录产物
type Credentials struct {
	BDUSS   string
	PTOKEN  string
	STOKEN  string
	Cookies string
}

// LoginOptions 传给策略的原始输入
type LoginOptions struct {
	Username string // password 策略
	Password string // password 策略

	Cookies string // cookies 策略
	BDUSS   string // bduss 策略
	PTOKEN  string // bduss 策略
	STOKEN  string // bduss 策略

	CDPAddr string // cdp 策略
	Phone   string // sms 策略(已禁用, 仅保留参数以便给出明确提示)
	Code    string // sms 策略(已禁用)
}

// LoginProvider 一种登录来源
type LoginProvider interface {
	// Name 策略名, 即 login -source=<name>
	Name() string
	// Login 执行登录, 返回统一凭证
	Login(opt LoginOptions) (Credentials, error)
}

var loginProviders = map[string]LoginProvider{}

// RegisterLoginProvider 注册一种登录来源
func RegisterLoginProvider(p LoginProvider) {
	if p == nil || p.Name() == "" {
		return
	}
	loginProviders[strings.ToLower(p.Name())] = p
}

// LoginProviderNames 返回已注册的策略名(排序后), 便于提示
func LoginProviderNames() []string {
	names := make([]string, 0, len(loginProviders))
	for n := range loginProviders {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ErrUnknownLoginProvider 策略名不存在
var ErrUnknownLoginProvider = fmt.Errorf("未知的登录方式")

// RunLoginBySource 按策略名执行登录
func RunLoginBySource(source string, opt LoginOptions) (Credentials, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	p, ok := loginProviders[source]
	if !ok {
		return Credentials{}, fmt.Errorf("%w: %q, 可选值: %s",
			ErrUnknownLoginProvider, source, strings.Join(LoginProviderNames(), ", "))
	}
	return p.Login(opt)
}

// ---------- 具体策略 ----------

// cookiesProvider 直接使用浏览器复制来的完整 Cookie
type cookiesProvider struct{}

func (cookiesProvider) Name() string { return "cookies" }

func (cookiesProvider) Login(opt LoginOptions) (Credentials, error) {
	if strings.TrimSpace(opt.Cookies) == "" {
		return Credentials{}, fmt.Errorf("login -source=cookies 需要提供 -cookies=\"BDUSS=...; STOKEN=...; PANPSC=...\"")
	}
	return Credentials{Cookies: opt.Cookies}, nil
}

// bdussProvider 使用 BDUSS(+PTOKEN/STOKEN)
type bdussProvider struct{}

func (bdussProvider) Name() string { return "bduss" }

func (bdussProvider) Login(opt LoginOptions) (Credentials, error) {
	if strings.TrimSpace(opt.BDUSS) == "" {
		return Credentials{}, fmt.Errorf("login -source=bduss 需要提供 -bduss=<BDUSS>")
	}
	return Credentials{BDUSS: opt.BDUSS, PTOKEN: opt.PTOKEN, STOKEN: opt.STOKEN}, nil
}

// qrcodeProvider 扫码登录
type qrcodeProvider struct{}

func (qrcodeProvider) Name() string { return "qrcode" }

func (qrcodeProvider) Login(opt LoginOptions) (Credentials, error) {
	bduss, ptoken, stoken, cookies, err := RunQRCodeLogin()
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{BDUSS: bduss, PTOKEN: ptoken, STOKEN: stoken, Cookies: cookies}, nil
}

// cdpProvider 从本机已登录的 Chrome 取 Cookie
type cdpProvider struct{}

func (cdpProvider) Name() string { return "cdp" }

func (cdpProvider) Login(opt LoginOptions) (Credentials, error) {
	bduss, ptoken, stoken, cookies, err := RunCDPLogin(opt.CDPAddr)
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{BDUSS: bduss, PTOKEN: ptoken, STOKEN: stoken, Cookies: cookies}, nil
}

// passwordProvider 用户名密码登录
type passwordProvider struct{}

func (passwordProvider) Name() string { return "password" }

func (passwordProvider) Login(opt LoginOptions) (Credentials, error) {
	bduss, ptoken, stoken, cookies, err := RunLogin(opt.Username, opt.Password)
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{BDUSS: bduss, PTOKEN: ptoken, STOKEN: stoken, Cookies: cookies}, nil
}

// smsProvider 手机号 + 短信验证码(已禁用)
//
// 原实现调用的 /v2/sapi/sendtsms 并不存在(/v2/sapi/* 是 catch-all), 不会真的下发短信;
// 网页版 passport 也没有短信登录入口。这里保留策略位, 但直接给出明确失败原因,
// 避免使用者拿着手机等一条不会来的验证码。
type smsProvider struct{}

func (smsProvider) Name() string { return "sms" }

// ErrSMSLoginUnavailable 短信登录不可用
var ErrSMSLoginUnavailable = fmt.Errorf(
	"短信验证码登录不可用: 百度未公开该接口(原实现的 /v2/sapi/sendtsms 不存在, 不会下发短信), " +
		"网页版也没有短信登录入口\n请改用: BaiduPCS-Go login -source=cdp (从本机已登录 Chrome 取 Cookie) " +
		"或 login -source=qrcode")

func (smsProvider) Login(opt LoginOptions) (Credentials, error) {
	return Credentials{}, ErrSMSLoginUnavailable
}

func init() {
	RegisterLoginProvider(cookiesProvider{})
	RegisterLoginProvider(bdussProvider{})
	RegisterLoginProvider(qrcodeProvider{})
	RegisterLoginProvider(cdpProvider{})
	RegisterLoginProvider(passwordProvider{})
	RegisterLoginProvider(smsProvider{})
}
