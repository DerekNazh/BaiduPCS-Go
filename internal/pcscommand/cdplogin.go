package pcscommand

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// CDP 登录: 直接复用本机已登录的 Chrome 的 Cookie
//
// 原理: Chrome 以 --remote-debugging-port 启动时, 暴露 Chrome DevTools Protocol。
// 通过 Storage.getCookies 一次性导出全部 Cookie, 取其中百度相关的那几个,
// 组装成 login -cookies 需要的格式, 交给原有的 SetupUserByBDUSS 落盘。
//
// 为什么不能只取 BDUSS: 网盘接口(ls/transfer/download)还需要 .pan.baidu.com
// 域下的 PANPSC, 只传 BDUSS 会返回 "代码: -6, 消息: 请重新登录"。
// 所以这里如果在 Cookie 里没看到 PANPSC, 会先用 Target.createTarget 打开一次
// 网盘首页, 让 Chrome 自己把 PANPSC 种下来, 再重新导出。

// 默认的 Chrome 调试地址
const cdpDefaultAddr = "127.0.0.1:9222"

// 需要导出的 Cookie 名, 按重要性排序
var cdpCookieNames = []string{
	"BDUSS", "BDUSS_BFESS",
	"STOKEN", "STOKEN_BFESS",
	"PTOKEN", "PTOKEN_BFESS",
	"BAIDUID", "BAIDUID_BFESS",
	"PANWEB", "PANPSC",
}

// 同一个 Cookie 名可能出现在多个域下, 优先级: pan > passport > 顶级域 > 其它
func cdpDomainWeight(domain string) int {
	switch strings.TrimPrefix(domain, ".") {
	case "pan.baidu.com":
		return 3
	case "passport.baidu.com":
		return 2
	case "baidu.com", "www.baidu.com":
		return 1
	default:
		return 0
	}
}

type cdpVersionResp struct {
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type cdpCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

type cdpGetCookiesResp struct {
	ID     int `json:"id"`
	Result struct {
		Cookies []cdpCookie `json:"cookies"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// cdpConnect 建立到 Chrome DevTools 的 WebSocket 连接
func cdpConnect(addr string) (*websocket.Conn, error) {
	if addr == "" {
		addr = cdpDefaultAddr
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(strings.TrimRight(addr, "/") + "/json/version")
	if err != nil {
		return nil, fmt.Errorf("连不上 Chrome 调试端口(%s): %v\n"+
			"请确认 Chrome 是用 --remote-debugging-port=9222 启动的", addr, err)
	}
	defer resp.Body.Close()

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var ver cdpVersionResp
	if err := json.Unmarshal(body, &ver); err != nil || ver.WebSocketDebuggerURL == "" {
		return nil, fmt.Errorf("Chrome 调试接口返回异常: %s", string(body))
	}

	conn, _, err := websocket.DefaultDialer.Dial(ver.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, fmt.Errorf("连接 Chrome 调试 WebSocket 失败: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	return conn, nil
}

// cdpSend 发送一条 CDP 指令, 返回匹配该 id 的响应
func cdpSend(conn *websocket.Conn, id int, method string, params interface{}) ([]byte, error) {
	msg := map[string]interface{}{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return nil, err
	}

	want := fmt.Sprintf("\"id\":%d", id)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		// 中间可能先收到其它事件, 跳过; id 匹配上了才是这次的结果
		if !bytes.Contains(data, []byte(want)) {
			continue
		}
		return data, nil
	}
}

// cdpListCookies 导出 Chrome 当前的全部 Cookie
func cdpListCookies(conn *websocket.Conn, id int) ([]cdpCookie, error) {
	data, err := cdpSend(conn, id, "Storage.getCookies", map[string]interface{}{})
	if err != nil {
		return nil, err
	}

	var resp cdpGetCookiesResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("Chrome 返回错误 %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result.Cookies, nil
}

// cdpOpenURL 用 Chrome 打开一个页面, 让站点自己种下会话 Cookie
func cdpOpenURL(conn *websocket.Conn, id int, url string) error {
	_, err := cdpSend(conn, id, "Target.createTarget", map[string]interface{}{"url": url})
	return err
}

// pickBaiduCookies 从全部 Cookie 里挑出百度登录需要的那些
func pickBaiduCookies(all []cdpCookie) (cookieStr string, hasBDUSS bool, hasPANPSC bool) {
	best := map[string]cdpCookie{}
	for _, ck := range all {
		if !strings.Contains(ck.Domain, "baidu.com") {
			continue
		}
		want := false
		for _, n := range cdpCookieNames {
			if ck.Name == n {
				want = true
				break
			}
		}
		if !want {
			continue
		}
		old, ok := best[ck.Name]
		if !ok || cdpDomainWeight(ck.Domain) > cdpDomainWeight(old.Domain) {
			best[ck.Name] = ck
		}
	}

	parts := make([]string, 0, len(best))
	for _, name := range cdpCookieNames {
		if ck, ok := best[name]; ok && ck.Value != "" {
			parts = append(parts, name+"="+ck.Value)
		}
	}
	_, hasBDUSS = best["BDUSS"]
	_, hasPANPSC = best["PANPSC"]
	return strings.Join(parts, "; "), hasBDUSS, hasPANPSC
}

// RunCDPLogin 从本机已登录的 Chrome 里取出百度 Cookie 并完成登录
// addr 为空时使用 127.0.0.1:9222
func RunCDPLogin(addr string) (bduss, ptoken, stoken, cookies string, err error) {
	if addr == "" {
		addr = cdpDefaultAddr
	}

	fmt.Println("正在从 Chrome 读取百度登录态...")
	conn, err := cdpConnect(addr)
	if err != nil {
		return
	}
	defer conn.Close()

	all, err := cdpListCookies(conn, 1)
	if err != nil {
		return "", "", "", "", fmt.Errorf("读取 Chrome Cookie 失败: %v", err)
	}

	cookies, hasBDUSS, hasPANPSC := pickBaiduCookies(all)
	if !hasBDUSS {
		return "", "", "", "", fmt.Errorf("该 Chrome 里没有百度登录态(未找到 BDUSS)\n" +
			"请先在这个 Chrome 里打开 https://pan.baidu.com 并登录, 然后重试")
	}

	// 缺 PANPSC 时, 打开一次网盘首页让它自己种上, 否则网盘接口会报 -6 请重新登录
	if !hasPANPSC {
		fmt.Println("未发现网盘会话 Cookie(PANPSC), 正在打开网盘首页补齐...")
		if err := cdpOpenURL(conn, 2, "https://pan.baidu.com/disk/main"); err != nil {
			return "", "", "", "", fmt.Errorf("打开网盘首页失败: %v", err)
		}
		time.Sleep(8 * time.Second)

		all, err = cdpListCookies(conn, 3)
		if err != nil {
			return "", "", "", "", fmt.Errorf("补齐后重新读取 Cookie 失败: %v", err)
		}
		cookies, hasBDUSS, hasPANPSC = pickBaiduCookies(all)
		if !hasPANPSC {
			fmt.Println("警告: 仍未取到 PANPSC, 若后续报 -6 请重新登录, 请在 Chrome 里打开 pan.baidu.com 后重试")
		}
	}

	if len(cookies) > 400 {
		fmt.Printf("已取到百度 Cookie(%d 字节, 含 BDUSS/STOKEN/PTOKEN%s)\n",
			len(cookies), map[bool]string{true: "/PANPSC", false: ""}[hasPANPSC])
	}
	return "", "", "", cookies, nil
}
