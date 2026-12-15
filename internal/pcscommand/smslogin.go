package pcscommand

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// smsLoginHome 先访问这个地址拿到 BAIDUID 等基础 Cookie
	smsLoginHome = "https://pan.baidu.com/"
	// smsLoginJump 登录成功后跳转的目标
	smsLoginJump = "https://pan.baidu.com/disk/home"
	// smsSessionFile 两步式短信登录的中间态, 存 token 与基础 Cookie
	smsSessionName = "baidupcs-go-sms-session.json"
)

// smsSession 短信登录第一步落盘的状态, 第二步凭它提交验证码
type smsSession struct {
	Phone   string `json:"phone"`
	GID     string `json:"gid"`
	Token   string `json:"token"`
	Cookies string `json:"cookies"`
}

type smsLoginTokenResp struct {
	ErrInfo struct {
		No string `json:"no"`
	} `json:"errInfo"`
	Data struct {
		Token string `json:"token"`
	} `json:"data"`
}

func smsSessionPath() string {
	return filepath.Join(os.TempDir(), smsSessionName)
}

// RunSMSLogin 用「手机号 + 短信验证码」登录百度帐号
//
// 分两步, 便于无交互环境(如脚本/远程)执行:
//  1. login -sms -phone=138xxxxxxxx            发短信, 把 token/基础 Cookie 存到临时文件
//  2. login -sms -phone=138xxxxxxxx -code=123456  提交验证码, 换取 BDUSS/PTOKEN/STOKEN
//
// 注意: 百度这条链路可能要求图形验证码(codeString), 出现时本命令会明确提示,
// 此时应改用 login -qrcode 或 login -cookies。
func RunSMSLogin(phone, code string) (bduss, ptoken, stoken, cookies string, err error) {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return "", "", "", "", fmt.Errorf("请用 -phone 指定手机号, 例如: login -sms -phone=138xxxxxxxx")
	}

	if strings.TrimSpace(code) == "" {
		return "", "", "", "", startSMSLogin(phone)
	}
	return finishSMSLogin(phone, strings.TrimSpace(code))
}

// startSMSLogin 第一步: 拿 token 并请求发送短信, 中间态落盘
func startSMSLogin(phone string) error {
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 25 * time.Second}

	// 先在网盘首页拿基础 Cookie, 否则 getapi 会返回异常 token
	if _, err := client.Get(smsLoginHome); err != nil {
		return fmt.Errorf("访问百度网盘首页失败: %s", err)
	}

	gid, err := randomGID()
	if err != nil {
		return err
	}

	token, err := fetchLoginToken(client, gid)
	if err != nil {
		return err
	}

	if err = sendSMS(client, gid, phone, token); err != nil {
		return err
	}

	// 保存基础 Cookie, 第二步提交验证码时要用同一个会话
	homeURL, _ := url.Parse(smsLoginHome)
	cookieStr := ""
	if homeURL != nil {
		parts := make([]string, 0, 8)
		for _, c := range jar.Cookies(homeURL) {
			parts = append(parts, c.Name+"="+c.Value)
		}
		cookieStr = strings.Join(parts, "; ")
	}

	sess := smsSession{Phone: phone, GID: gid, Token: token, Cookies: cookieStr}
	data, _ := json.MarshalIndent(sess, "", "  ")
	if err = ioutil.WriteFile(smsSessionPath(), data, 0600); err != nil {
		return fmt.Errorf("保存短信登录状态失败: %s", err)
	}

	fmt.Println("已请求向", phone, "发送短信验证码, 请查收")
	fmt.Printf("收到验证码后执行: login -sms -phone=%s -code=<验证码>\n", phone)
	return ErrSMSCodeRequired
}

// finishSMSLogin 第二步: 提交验证码换取凭证
func finishSMSLogin(phone, code string) (bduss, ptoken, stoken, cookies string, err error) {
	raw, err := ioutil.ReadFile(smsSessionPath())
	if err != nil {
		return "", "", "", "", fmt.Errorf("没有找到短信登录状态, 请先执行 login -sms -phone=%s", phone)
	}

	var sess smsSession
	if err = json.Unmarshal(raw, &sess); err != nil {
		return "", "", "", "", fmt.Errorf("短信登录状态已损坏, 请重新执行 login -sms -phone=%s", phone)
	}
	if sess.Phone != phone {
		return "", "", "", "", fmt.Errorf("手机号与上次请求不一致(上次是 %s), 请重新发起", sess.Phone)
	}

	form := url.Values{}
	form.Set("staticpage", smsLoginJump)
	form.Set("charset", "utf-8")
	form.Set("token", sess.Token)
	form.Set("tpl", "netdisk")
	form.Set("subpro", "")
	form.Set("apiver", "v3")
	form.Set("tt", fmt.Sprintf("%d", time.Now().UnixNano()/1e6))
	form.Set("codestring", "")
	form.Set("safeflg", "0")
	form.Set("u", smsLoginJump)
	form.Set("isphone", "1")
	form.Set("username", phone)
	form.Set("smscode", code)
	form.Set("gid", sess.GID)

	client := &http.Client{
		Timeout: 25 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// 不跟随跳转, 否则丢掉第一次响应上的 Set-Cookie
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequest("POST", baiduPassportBase+"/v2/api/?login", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", smsLoginHome)
	if sess.Cookies != "" {
		req.Header.Set("Cookie", sess.Cookies)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", "", fmt.Errorf("提交短信验证码失败: %s", err)
	}
	defer resp.Body.Close()

	body, _ := ioutil.ReadAll(resp.Body)
	if qrDebug {
		fmt.Printf("[debug] login: status=%d location=%s body=%s\n",
			resp.StatusCode, resp.Header.Get("Location"), truncate(string(body), 300))
	}

	cookieMap := map[string]string{}
	for _, c := range resp.Cookies() {
		cookieMap[c.Name] = c.Value
	}
	bduss = cookieMap["BDUSS"]
	ptoken = cookieMap["PTOKEN"]
	stoken = cookieMap["STOKEN"]

	if bduss == "" {
		return "", "", "", "", fmt.Errorf("短信登录未成功: %s", parseLoginErr(body, resp.Header.Get("Location")))
	}

	os.Remove(smsSessionPath())

	parts := make([]string, 0, len(cookieMap))
	for k, v := range cookieMap {
		parts = append(parts, k+"="+v)
	}
	cookies = strings.Join(parts, "; ")
	return bduss, ptoken, stoken, cookies, nil
}

// ErrSMSCodeRequired 表示短信已发出, 需要下一步提交验证码
var ErrSMSCodeRequired = fmt.Errorf("waiting for sms code")

// fetchLoginToken 拿本次登录的 token
func fetchLoginToken(client *http.Client, gid string) (string, error) {
	u := fmt.Sprintf("%s/v2/api/?getapi&class=login&tpl=netdisk&tangram_guid=%s&apiver=v3&tt=%d",
		baiduPassportBase, gid, time.Now().UnixNano()/1e6)

	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Referer", smsLoginHome)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取登录 token 失败: %s", err)
	}
	defer resp.Body.Close()

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取登录 token 响应失败: %s", err)
	}

	var tr smsLoginTokenResp
	// getapi 返回的不是严格 JSON(loginrecord 里用了单引号), 直接反序列化会失败, 先做容错解析
	if err = json.Unmarshal(body, &tr); err != nil || len(tr.Data.Token) < 16 {
		tr.Data.Token = matchJSONString(string(body), "token")
	}
	if len(tr.Data.Token) < 16 {
		return "", fmt.Errorf("获取登录 token 失败, 服务端返回: %s", truncate(string(body), 200))
	}
	return tr.Data.Token, nil
}

// matchJSONString 从非严格 JSON 文本里抠出 "key":"value" 的 value
func matchJSONString(s, key string) string {
	re := regexp.MustCompile(`"` + key + `"\s*:\s*"([^"]{16,})"`)
	if m := re.FindStringSubmatch(s); len(m) == 2 {
		return m[1]
	}
	return ""
}

// sendSMS 请求发送短信验证码
func sendSMS(client *http.Client, gid, phone, token string) error {
	form := url.Values{}
	form.Set("tpl", "netdisk")
	form.Set("apiver", "v3")
	form.Set("tt", fmt.Sprintf("%d", time.Now().UnixNano()/1e6))
	form.Set("gid", gid)
	form.Set("username", phone)
	form.Set("token", token)

	req, err := http.NewRequest("POST", baiduPassportBase+"/v2/sapi/sendtsms", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", smsLoginHome)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求发送短信失败: %s", err)
	}
	defer resp.Body.Close()

	body, _ := ioutil.ReadAll(resp.Body)
	if qrDebug {
		fmt.Printf("[debug] sendtsms: status=%d body=%s\n", resp.StatusCode, truncate(string(body), 300))
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("请求发送短信失败, HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return nil
}

// parseLoginErr 从跳转页或 Location 里提取 err_no, 便于定位失败原因
func parseLoginErr(body []byte, location string) string {
	s := string(body) + " " + location
	if strings.Contains(s, "vcodetype=") && strings.Contains(s, "codeString=") {
		if !strings.Contains(s, "codeString=&") && !strings.Contains(s, "codeString=&amp;") {
			return "百度要求图形验证码, 这条链路走不通, 请改用 login -qrcode 或 login -cookies"
		}
	}
	for _, key := range []string{"err_no=", "errno="} {
		if i := strings.Index(s, key); i >= 0 {
			rest := s[i+len(key):]
			if j := strings.IndexAny(rest, "&\"' "); j > 0 {
				return "服务端返回 " + key + rest[:j]
			}
		}
	}
	return "服务端未返回 BDUSS, 原始返回: " + truncate(s, 200)
}

// truncate 截断过长的调试输出
func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
