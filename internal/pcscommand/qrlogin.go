package pcscommand

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	baiduPassportBase = "https://passport.baidu.com"
	// qrLoginOverallTimeout 整个扫码流程的总时长上限
	qrLoginOverallTimeout = 300 * time.Second
	// qrPollTimeout 单次长轮询的等待上限
	qrPollTimeout = 35 * time.Second
	// qrPollInterval 两次轮询之间的间隔
	qrPollInterval = 1 * time.Second
)

// qrDebug 打开后会把 unicast 原始返回打印出来, 便于排查状态误判
// 用法: set BAIDUPCS_GO_QRDEBUG=1 && BaiduPCS-Go.exe login -qrcode
var qrDebug = os.Getenv("BAIDUPCS_GO_QRDEBUG") != ""

var (
	// ErrQRCodeLoginTimeout 扫码超时
	ErrQRCodeLoginTimeout = fmt.Errorf("扫码登录超时, 请重新运行 login -qrcode")
	// ErrQRCodeLoginCanceled 用户在手机端取消了登录
	ErrQRCodeLoginCanceled = fmt.Errorf("手机端取消了登录")
)

type qrCodeResp struct {
	Errno  int    `json:"errno"`
	ImgURL string `json:"imgurl"`
	Sign   string `json:"sign"`
	Prompt string `json:"prompt"`
}

type qrPollResp struct {
	Errno    int    `json:"errno"`
	ChannelV string `json:"channel_v"`
}

// qrChannelV 是 channel_v 里再嵌套一层的 JSON
//
//	{"status":0,"v":"<手机确认后返回的临时 BDUSS>","u":null}
type qrChannelV struct {
	Status int    `json:"status"`
	V      string `json:"v"`
	U      string `json:"u"`
}

// RunQRCodeLogin 通过百度扫码登录获取 bduss/ptoken/stoken/cookies
//
// 流程:
//  1. GET  /v2/api/getqrcode  取二维码 sign 与图片地址
//  2. GET  /v2/api/qrcode     下载二维码 PNG 并交给本机图片查看器打开
//  3. GET  /channel/unicast   长轮询扫码状态, 手机确认后返回 BDUSS
//  4. GET  /v2/api/bdusslogin 用 BDUSS 换取完整 Cookie(BDUSS/PTOKEN/STOKEN)
func RunQRCodeLogin() (bduss, ptoken, stoken, cookies string, err error) {
	gid, err := randomGID()
	if err != nil {
		return "", "", "", "", err
	}

	client := &http.Client{Timeout: 20 * time.Second}
	code, err := fetchQRCode(client, gid)
	if err != nil {
		return "", "", "", "", err
	}

	// 先把二维码链接打出来: 浏览器打开该链接就是二维码图片, 方便远程/无图形界面时使用
	imgURL := strings.ReplaceAll(code.ImgURL, `\/`, `/`)
	if !strings.HasPrefix(imgURL, "http") {
		imgURL = "https://" + strings.TrimPrefix(imgURL, "//")
	}
	fmt.Println("二维码链接:", imgURL)
	fmt.Println("(在任一浏览器打开上面的链接就是二维码, 手机扫屏幕即可; 链接 5 分钟内有效)")

	imgPath, err := downloadQRCodeImg(client, code.ImgURL)
	if err != nil {
		return "", "", "", "", err
	}
	fmt.Println("二维码图片已保存:", imgPath)
	openFile(imgPath)
	fmt.Println("请使用 百度 App 或 百度网盘 App 扫码, 并在手机上点击确认登录...")
	if code.Prompt != "" {
		fmt.Println("提示:", code.Prompt)
	}

	qrBDUSS, err := waitQRCodeConfirmed(gid, code.Sign)
	if err != nil {
		return "", "", "", "", err
	}
	fmt.Println("扫码确认成功, 正在换取登录凭证...")

	bduss, ptoken, stoken, cookies, err = exchangeCookies(qrBDUSS)
	if err != nil {
		return "", "", "", "", err
	}
	return bduss, ptoken, stoken, cookies, nil
}

// fetchQRCode 获取二维码信息
func fetchQRCode(client *http.Client, gid string) (*qrCodeResp, error) {
	u := fmt.Sprintf("%s/v2/api/getqrcode?lp=pc&qrlogin=1&tpl=netdisk&apiver=v3&tt=%d&class=login&gid=%s&callback=cb",
		baiduPassportBase, time.Now().UnixNano()/1e6, gid)
	body, err := httpGetJSONP(client, u)
	if err != nil {
		return nil, fmt.Errorf("获取二维码失败: %s", err)
	}

	var resp qrCodeResp
	if err = json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析二维码响应失败: %s", err)
	}
	if resp.Errno != 0 || resp.Sign == "" {
		return nil, fmt.Errorf("获取二维码失败, errno=%d", resp.Errno)
	}
	return &resp, nil
}

// downloadQRCodeImg 下载二维码图片到临时目录
func downloadQRCodeImg(client *http.Client, imgURL string) (string, error) {
	imgURL = strings.ReplaceAll(imgURL, `\/`, `/`)
	if !strings.HasPrefix(imgURL, "http") {
		imgURL = "https://" + strings.TrimPrefix(imgURL, "//")
	}

	resp, err := client.Get(imgURL)
	if err != nil {
		return "", fmt.Errorf("下载二维码图片失败: %s", err)
	}
	defer resp.Body.Close()

	data, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取二维码图片失败: %s", err)
	}
	if len(data) < 100 {
		return "", fmt.Errorf("二维码图片内容异常, 长度 %d", len(data))
	}

	path := filepath.Join(os.TempDir(), fmt.Sprintf("baidupcs-go-qrcode-%d.png", time.Now().Unix()))
	if err = ioutil.WriteFile(path, data, 0644); err != nil {
		return "", fmt.Errorf("保存二维码图片失败: %s", err)
	}
	return path, nil
}

// waitQRCodeConfirmed 长轮询等待手机端扫码并确认
func waitQRCodeConfirmed(gid, sign string) (string, error) {
	client := &http.Client{Timeout: qrPollTimeout}
	deadline := time.Now().Add(qrLoginOverallTimeout)
	scanned := false

	for {
		if time.Now().After(deadline) {
			return "", ErrQRCodeLoginTimeout
		}

		u := fmt.Sprintf("%s/channel/unicast?channel_id=%s&tpl=netdisk&gid=%s&apiver=v3&tt=%d&callback=cb&_=%d",
			baiduPassportBase, sign, gid, time.Now().UnixNano()/1e6, time.Now().UnixNano()/1e6)

		body, err := httpGetJSONP(client, u)
		if err != nil {
			// 长轮询超时属于正常等待, 继续下一轮
			if isTimeout(err) {
				continue
			}
			return "", fmt.Errorf("查询扫码状态失败: %s", err)
		}

		var resp qrPollResp
		if err = json.Unmarshal(body, &resp); err != nil {
			return "", fmt.Errorf("解析扫码状态失败: %s", err)
		}

		if qrDebug {
			fmt.Printf("[debug] unicast: %s\n", string(body))
		}

		// errno 非 0 且没有 channel_v, 说明这次轮询没有携带有意义的状态
		if resp.ChannelV == "" {
			switch resp.Errno {
			case 0:
				// 正常等待, 继续下一轮
			case 2:
				return "", ErrQRCodeLoginCanceled
			default:
				// 以前这里把 errno==1 当成"已扫码", 是错的:
				// 未扫码时 unicast 只会超时, errno==1 并不代表有人扫过。
				// 保留原始返回, 避免再次凭空猜测状态。
				if qrDebug {
					fmt.Printf("[debug] unicast 未知状态 errno=%d\n", resp.Errno)
				}
			}
			time.Sleep(qrPollInterval)
			continue
		}

		var cv qrChannelV
		if err = json.Unmarshal([]byte(resp.ChannelV), &cv); err != nil {
			if qrDebug {
				fmt.Printf("[debug] channel_v 解析失败: %s\n", resp.ChannelV)
			}
			time.Sleep(qrPollInterval)
			continue
		}

		// 手机点"确认登录"后, v 里是临时 BDUSS
		if cv.V != "" {
			return cv.V, nil
		}
		if cv.Status == 1 && !scanned {
			scanned = true
			fmt.Println("手机已扫码, 请在手机上点击「确认登录」...")
		}
		time.Sleep(qrPollInterval)
	}
}

// exchangeCookies 用扫码得到的 BDUSS 换取完整 Cookie
func exchangeCookies(qrBDUSS string) (bduss, ptoken, stoken, cookies string, err error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", "", "", "", err
	}
	client := &http.Client{
		Jar:     jar,
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	u := fmt.Sprintf("%s/v2/api/bdusslogin?bduss=%s&u=%s&tpl=netdisk&apiver=v3&tt=%d&callback=cb",
		baiduPassportBase,
		url.QueryEscape(qrBDUSS),
		url.QueryEscape("https://pan.baidu.com/disk/home"),
		time.Now().UnixNano()/1e6)

	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return "", "", "", "", err
	}
	req.Header.Set("User-Agent", defaultPassportUA)
	req.Header.Set("Referer", "https://pan.baidu.com/")

	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", "", fmt.Errorf("换取登录凭证失败: %s", err)
	}
	defer resp.Body.Close()

	// 优先从 Cookie Jar 里取, 兼容部分字段只出现在 Set-Cookie 的情况
	jarCookies := jar.Cookies(mustParseURL(baiduPassportBase))
	get := func(name string) string {
		for _, c := range jarCookies {
			if c.Name == name && c.Value != "" {
				return c.Value
			}
		}
		return ""
	}

	bduss = get("BDUSS")
	if bduss == "" {
		bduss = qrBDUSS
	}
	ptoken = get("PTOKEN")
	stoken = get("STOKEN")

	parts := make([]string, 0, 4)
	parts = append(parts, "BDUSS="+bduss)
	if ptoken != "" {
		parts = append(parts, "PTOKEN="+ptoken)
	}
	if stoken != "" {
		parts = append(parts, "STOKEN="+stoken)
	}
	cookies = strings.Join(parts, "; ") + "; "

	if stoken == "" {
		fmt.Println("警告: 未取到 STOKEN, 转存功能可能不可用, 请重试扫码登录")
	}
	return bduss, ptoken, stoken, cookies, nil
}

const defaultPassportUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// httpGetJSONP 发起请求并剥离 JSONP 外壳, 返回 JSON 主体
func httpGetJSONP(client *http.Client, u string) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultPassportUA)
	req.Header.Set("Referer", "https://pan.baidu.com/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	s := strings.TrimSpace(string(data))
	start := strings.Index(s, "(")
	end := strings.LastIndex(s, ")")
	if start >= 0 && end > start {
		s = s[start+1 : end]
	}
	if s == "" {
		return nil, fmt.Errorf("响应为空")
	}
	return []byte(s), nil
}

// randomGID 生成 API 需要的 gid (32 位大写十六进制)
func randomGID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(buf)), nil
}

func mustParseURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	return u
}

func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(interface{ Timeout() bool }); ok && e.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "timeout") ||
		strings.Contains(strings.ToLower(err.Error()), "超时")
}

// openFile 调用系统默认程序打开文件 (失败不影响流程)
func openFile(path string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", path)
	case "darwin":
		cmd = exec.Command("open", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	_ = cmd.Start()
}
