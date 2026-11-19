package miservice

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"
	"ninego/log"
)

type Account struct {
	client     *http.Client
	username   string
	password   string
	tokenStore TokenStore
	token      *Tokens
}

func NewAccount(username string, password string, tokenStore TokenStore) *Account {
	j, _ := cookiejar.New(nil)
	return &Account{
		client: &http.Client{
			Jar: j,
		},
		username:   username,
		password:   password,
		tokenStore: tokenStore,
	}
}

// sid: service id, like "xiaomiio", "micoapi", "mina"
//
// 登录策略与 mijia-api（apis.py）一致，按优先级：
//  1. 已有 passToken 时走静默续期（serviceLogin → GET location → Cookie 取 serviceToken）
//  2. 配置了账号密码时，退回原来的密码登录（serviceLoginAuth2）
//  3. 都不行则走二维码登录（longPolling/loginUrl + lp 长轮询，米家 App 扫码）
func (ma *Account) Login(sid string) error {
	var err error

	ma.loadToken()
	if ma.token == nil {
		ma.token = NewTokens()
		ma.token.UserName = ma.username
	}
	ma.ensureIdentity()

	// 已保存过该 sid 的 serviceToken，直接复用；
	// 只有它过期被服务端拒绝（401/auth）时才清掉并重新续期，避免每次启动都扫码。
	if t, ok := ma.token.Sids[sid]; ok && t.ServiceToken != "" {
		ma.saveToken()
		log.Debug("复用已保存的 serviceToken", sid)
		return nil
	}

	// 1) passToken 静默续期
	if ma.token.PassToken != "" {
		if err = ma.refreshToken(sid); err == nil {
			ma.saveToken()
			return nil
		}
		log.Debug("passToken 续期失败，尝试其他登录方式", err)
	}

	// 2) 密码登录（保留原有能力）
	if ma.username != "" && ma.password != "" {
		if err = ma.passwordLogin(sid); err == nil {
			ma.saveToken()
			return nil
		}
		log.Error("密码登录失败", err)
	}

	// 3) 二维码登录
	if err = ma.QRLogin(sid); err != nil {
		return err
	}
	ma.saveToken()
	return nil
}

func (ma *Account) loadToken() {
	if ma.token != nil || ma.tokenStore == nil {
		return
	}
	tokens, err := ma.tokenStore.LoadToken()
	if err != nil || tokens == nil {
		return
	}
	if tokens.UserName != ma.username {
		ma.tokenStore.SaveToken(nil)
		return
	}
	if tokens.Sids == nil {
		tokens.Sids = make(map[string]SidToken)
	}
	ma.token = tokens
}

func (ma *Account) saveToken() {
	if ma.tokenStore != nil {
		ma.tokenStore.SaveToken(ma.token)
	}
}

// ensureIdentity 补齐设备指纹（deviceId / pass_o / UA / locale），与米家 App 保持一致
func (ma *Account) ensureIdentity() {
	t := ma.token
	if t.Locale == "" {
		t.Locale = "zh_CN"
	}
	if t.DeviceId == "" {
		t.DeviceId = strings.ToUpper(getRandom(16))
	}
	if t.PassO == "" {
		t.PassO = randomHex(16)
	}
	if t.UA == "" {
		country := "CN"
		if i := strings.Index(t.Locale, "_"); i >= 0 && i+1 < len(t.Locale) {
			country = t.Locale[i+1:]
		}
		id1 := strings.ToUpper(getRandom(40))
		id2 := strings.ToUpper(getRandom(32))
		id3 := strings.ToUpper(getRandom(32))
		id4 := strings.ToUpper(getRandom(40))
		t.UA = fmt.Sprintf("Android-15-11.0.701-Xiaomi-23046RP50C-OS2.0.212.0.VMYCNXM-%s-%s-%s-%s-SmartHome-MI_APP_STORE-%s|%s|%s-64",
			id1, country, id3, id2, id1, id4, t.PassO)
	}
}

func (ma *Account) userAgent() string {
	if ma.token != nil && ma.token.UA != "" {
		return ma.token.UA
	}
	return UA
}

// authCookies 对应 apis.py 中 _get_location 携带的 Cookie
func (ma *Account) authCookies() []*http.Cookie {
	cookies := []*http.Cookie{
		// sdkVersion=3.9 是 passport 返回 ssecurity/nonce 的关键（旧版密码流程一直带着）
		{Name: "sdkVersion", Value: "3.9"},
		{Name: "deviceId", Value: ma.token.DeviceId},
		{Name: "pass_o", Value: ma.token.PassO},
		{Name: "uLocale", Value: ma.token.Locale},
	}
	if ma.token.PassToken != "" {
		cookies = append(cookies,
			&http.Cookie{Name: "userId", Value: ma.token.UserId},
			&http.Cookie{Name: "passToken", Value: ma.token.PassToken},
		)
	}
	if ma.token.CUserID != "" {
		cookies = append(cookies, &http.Cookie{Name: "cUserId", Value: ma.token.CUserID})
	}
	return cookies
}

func (ma *Account) applyLoginResp(resp *loginResp) {
	if resp.UserID != 0 {
		ma.token.UserId = fmt.Sprint(resp.UserID)
	}
	if resp.PassToken != "" {
		ma.token.PassToken = resp.PassToken
	}
	if resp.CUserID != "" {
		ma.token.CUserID = resp.CUserID
	}
}

// passwordLogin 是原来的密码登录流程（serviceLoginAuth2 + clientSign）
func (ma *Account) passwordLogin(sid string) error {
	cookies := ma.authCookies()
	resp, err := ma.serviceLogin(fmt.Sprintf("serviceLogin?sid=%s&_json=true&_locale=%s", sid, ma.token.Locale), nil, cookies)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		data := url.Values{
			"_json":    {"true"},
			"qs":       {resp.Qs},
			"sid":      {resp.Sid},
			"_sign":    {resp.Sign},
			"callback": {resp.Callback},
			"user":     {ma.username},
			"hash":     {strings.ToUpper(fmt.Sprintf("%x", md5.Sum([]byte(ma.password))))},
		}
		resp, err = ma.serviceLogin("serviceLoginAuth2", data, cookies)
		if err != nil {
			log.Error("serviceLoginAuth2 error", err)
			return err
		}
		if resp.Code != 0 {
			return errors.New(fmt.Sprintf("Code Error: %v", resp))
		}
	}
	ma.applyLoginResp(resp)

	serviceToken, err := ma.securityTokenService(resp.Location, resp.Ssecurity, resp.Nonce)
	if err != nil {
		log.Error("securityTokenService error", err)
		return err
	}
	ma.token.Sids[sid] = SidToken{
		Ssecurity:    resp.Ssecurity,
		ServiceToken: serviceToken,
		Nonce:        resp.Nonce,
	}
	return nil
}

// refreshToken 用 passToken 静默续期，对应 apis.py 的 _get_location
func (ma *Account) refreshToken(sid string) error {
	// 复用上次登录保存的 ssecurity/nonce：
	// 静默 serviceLogin 的响应通常不带这两个字段，缺了就算不出正确的 clientSign。
	var fbSsecurity string
	var fbNonce int64
	if t, ok := ma.token.Sids[sid]; ok {
		fbSsecurity = t.Ssecurity
		fbNonce = t.Nonce
	}
	return ma.refreshTokenWith(sid, fbSsecurity, fbNonce)
}

// refreshTokenWith 用 passToken 静默续期。
// fbSsecurity/fbNonce 是兜底值：扫码流程 lp 返回的 ssecurity/nonce。
// 静默 serviceLogin 的响应通常不带这两个字段，缺了就算不出正确的 clientSign。
func (ma *Account) refreshTokenWith(sid, fbSsecurity string, fbNonce int64) error {
	resp, err := ma.serviceLogin(
		fmt.Sprintf("serviceLogin?sid=%s&_json=true&_locale=%s", sid, ma.token.Locale),
		nil, ma.authCookies())
	if err != nil {
		return err
	}
	if resp.Code != 0 || resp.Location == "" {
		return errors.New("passToken 已失效")
	}

	ssecurity := resp.Ssecurity
	if ssecurity == "" {
		ssecurity = fbSsecurity
	}
	nonce := resp.Nonce
	if nonce == 0 {
		nonce = fbNonce
	}

	// 和密码登录一致：先 clientSign（micoapi/xiaomiio 的 STS 需要）
	if ssecurity != "" && nonce != 0 {
		got := make(map[string]string)
		if st, _, _ := ma.stsGet(ma.client, secureUrl(resp.Location, ssecurity, nonce), got); st != "" {
			ma.token.Sids[sid] = SidToken{Ssecurity: ssecurity, ServiceToken: st, Nonce: nonce}
			ma.applyLoginResp(resp)
			log.Debug("clientSign 续期成功", sid)
			return nil
		}
	}

	// 退回裸 GET（mijia 风格）
	if cookies, _, err := fetchCookies(resp.Location, ma.userAgent(), 30*time.Second); err == nil {
		if st := cookies["serviceToken"]; st != "" && ssecurity != "" {
			ma.token.Sids[sid] = SidToken{Ssecurity: ssecurity, ServiceToken: st, Nonce: nonce}
			ma.applyLoginResp(resp)
			if v := cookies["userId"]; v != "" {
				ma.token.UserId = v
			}
			if v := cookies["cUserId"]; v != "" {
				ma.token.CUserID = v
			}
			log.Debug("passToken 静默续期成功", sid)
			return nil
		}
	}

	return errors.New("换取 serviceToken 失败")
}

type qrLoginResp struct {
	Psecurity string          `json:"psecurity"`
	Ssecurity string          `json:"ssecurity"`
	PassToken string          `json:"passToken"`
	UserID    int64           `json:"userId"`
	CUserID   string          `json:"cUserId"`
	Location  string          `json:"location"`
	Nonce     json.RawMessage `json:"nonce"`
	Code      int             `json:"code"`
	Desc      string          `json:"desc"`
}

// QRLogin 使用米家 App 扫码登录，对应 apis.py 的 QRlogin / _get_qr_login_data / _complete_qr_login
func (ma *Account) QRLogin(sid string) error {
	resp, err := ma.serviceLogin(
		fmt.Sprintf("serviceLogin?sid=%s&_json=true&_locale=%s", sid, ma.token.Locale),
		nil, ma.authCookies())
	if err != nil {
		return err
	}
	// 此时其实 passToken 仍有效，直接走续期
	if resp.Code == 0 && resp.Location != "" {
		return ma.refreshToken(sid)
	}

	q := url.Values{}
	q.Set("qs", resp.Qs)
	q.Set("sid", firstNonEmpty(resp.Sid, sid))
	q.Set("_sign", resp.Sign)
	q.Set("callback", resp.Callback)
	q.Set("theme", "")
	q.Set("bizDeviceType", "")
	q.Set("_hasLogo", "false")
	q.Set("_qrsize", "240")
	q.Set("_dc", strconv.FormatInt(time.Now().UnixMilli(), 10))

	var qr struct {
		LoginUrl string `json:"loginUrl"`
		Qr       string `json:"qr"`
		Lp       string `json:"lp"`
	}
	if _, err := ma.getJSON("https://account.xiaomi.com/longPolling/loginUrl?"+q.Encode(), &qr); err != nil {
		return err
	}
	if qr.Lp == "" {
		return errors.New("获取二维码登录地址失败")
	}

	log.Info("请使用米家 APP 扫描二维码登录")
	log.Info("二维码图片链接:", qr.Qr)
	log.Info("二维码登录链接:", qr.LoginUrl)

	// 与 apis.py 一致：lp 长轮询和回调必须用同一个 Session（Cookie Jar）。
	// 回调阶段服务端依赖 lp 阶段下发的会话 Cookie，换新的 Jar 会导致
	// 回调不返回 serviceToken（扫码成功但登录失败）。
	jar, _ := cookiejar.New(nil)
	collected := make(map[string]string)
	session := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// 收集整条重定向链上的 Set-Cookie，避免最终响应里看不到中间跳转设置的 Cookie
			if len(via) > 0 {
				if r := via[len(via)-1].Response; r != nil {
					collectCookies(collected, r)
				}
			}
			return nil
		},
	}

	body, err := ma.longPoll(session, qr.Lp, 120*time.Second, collected)
	if err != nil {
		return err
	}
	var lp qrLoginResp
	if err := json.Unmarshal(stripStart(body), &lp); err != nil {
		return err
	}
	if lp.Code != 0 {
		return fmt.Errorf("扫码登录失败: code=%d %s", lp.Code, lp.Desc)
	}
	if lp.Location == "" {
		return errors.New("扫码登录失败: 未返回回调地址")
	}

	log.Debug("qr lp resp", string(stripStart(body)))

	// 扫码成功即拿到账号级凭证，先写入 token，后面的 STS/续期都依赖它们
	if lp.UserID != 0 {
		ma.token.UserId = fmt.Sprint(lp.UserID)
	}
	if lp.PassToken != "" {
		ma.token.PassToken = lp.PassToken
	}
	if lp.CUserID != "" {
		ma.token.CUserID = lp.CUserID
	}
	if v := collected["userId"]; v != "" {
		ma.token.UserId = v
	}
	if v := collected["cUserId"]; v != "" {
		ma.token.CUserID = v
	}

	// lp 里的 ssecurity/nonce 是 STS 签名的依据（静默 serviceLogin 响应通常不带这两个字段）
	var lpNonce int64
	if len(lp.Nonce) > 0 {
		_ = json.Unmarshal(lp.Nonce, &lpNonce)
	}

	var respBody []byte
	st := ""

	// 1) 优先 clientSign：micoapi/mina 的 STS 必须签名，
	//    且必须用扫码 Session（带会话 Cookie）。
	//    注意不能先发裸 GET —— 那会提前消费一次性 ticket，导致后面签名请求失效。
	if lp.Ssecurity != "" && lpNonce != 0 {
		if tok, b, _ := ma.stsGet(session, secureUrl(lp.Location, lp.Ssecurity, lpNonce), collected); tok != "" {
			st = tok
		} else {
			respBody = b
		}
	}

	// 2) 退回裸 GET（mijia 风格）
	if st == "" {
		if tok, b, _ := ma.stsGet(session, lp.Location, collected); tok != "" {
			st = tok
		} else if b != nil {
			respBody = b
		}
	}

	// 3) 最后兜底：用刚拿到的 passToken 走标准静默续期，
	//    并用 lp 的 ssecurity/nonce 补位（静默登录响应里没有这两个字段）
	if st == "" {
		if err := ma.refreshTokenWith(sid, lp.Ssecurity, lpNonce); err == nil {
			log.Info("扫码登录成功（passToken 续期换取 serviceToken）", sid)
			return nil
		}
	}

	if st == "" {
		log.Debug("扫码回调未返回 serviceToken", "location", lp.Location,
			"cookies", collected, "body", string(respBody),
			"ssecurity", lp.Ssecurity, "nonce", lpNonce)
		return errors.New("扫码登录失败: 未获取到 serviceToken")
	}
	ma.token.Sids[sid] = SidToken{Ssecurity: lp.Ssecurity, ServiceToken: st, Nonce: lpNonce}
	log.Info("扫码登录成功", sid)
	return nil
}

// stsGet 用指定 Client 请求 STS，并从 Cookie 中取 serviceToken
func (ma *Account) stsGet(client *http.Client, u string, collected map[string]string) (string, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", ma.userAgent())
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	collectCookies(collected, resp)
	body, _ := io.ReadAll(resp.Body)
	if v := collected["serviceToken"]; v != "" {
		return v, body, nil
	}
	return "", body, nil
}

func (ma *Account) longPoll(client *http.Client, u string, timeout time.Duration, collected map[string]string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ma.userAgent())
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("扫码超时，请重试")
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("扫码请求失败: %d", resp.StatusCode)
	}
	collectCookies(collected, resp)
	return io.ReadAll(resp.Body)
}

func collectCookies(dst map[string]string, resp *http.Response) {
	if dst == nil || resp == nil {
		return
	}
	for _, c := range resp.Cookies() {
		dst[c.Name] = c.Value
	}
}

func (ma *Account) getJSON(u string, out any) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ma.userAgent())
	resp, err := ma.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("请求失败: %s %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	body = stripStart(body)
	if out != nil {
		return body, json.Unmarshal(body, out)
	}
	return body, nil
}

// fetchCookies GET 一个 URL（自动跟随跳转），返回最终 URL 的 Cookie 集合
func fetchCookies(u, ua string, timeout time.Duration) (map[string]string, []byte, error) {
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", ua)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	cookies := make(map[string]string)
	for _, c := range jar.Cookies(resp.Request.URL) {
		cookies[c.Name] = c.Value
	}
	return cookies, body, nil
}

func stripStart(body []byte) []byte {
	const tag = "&&&START&&&"
	if i := bytes.Index(body, []byte(tag)); i >= 0 {
		return body[i+len(tag):]
	}
	return body
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func randomHex(n int) string {
	const charset = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = charset[rand.Intn(len(charset))]
	}
	return string(b)
}

type loginResp struct {
	Qs             string      `json:"qs"`
	Ssecurity      string      `json:"ssecurity"`
	Code           int         `json:"code"`
	PassToken      string      `json:"passToken"`
	Description    string      `json:"description"`
	SecurityStatus int         `json:"securityStatus"`
	Nonce          int64       `json:"nonce"`
	UserID         int64       `json:"userId"`
	CUserID        string      `json:"cUserId"`
	Result         string      `json:"result"`
	Psecurity      string      `json:"psecurity"`
	CaptchaURL     interface{} `json:"captchaUrl"`
	Location       string      `json:"location"`
	Pwd            int         `json:"pwd"`
	Child          int         `json:"child"`
	Desc           string      `json:"desc"`

	ServiceParam string `json:"serviceParam"`
	Sign         string `json:"_sign"`
	Sid          string `json:"sid"`
	Callback     string `json:"callback"`
}

func (ma *Account) serviceLogin(uri string, data url.Values, cookies []*http.Cookie) (*loginResp, error) {
	headers := http.Header{
		"User-Agent": []string{ma.userAgent()},
	}
	var reqBody io.Reader
	method := http.MethodGet
	if data != nil {
		reqBody = strings.NewReader(data.Encode())
		method = http.MethodPost
		headers.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req, _ := http.NewRequest(method, "https://account.xiaomi.com/pass/"+uri, reqBody)
	req.Header = headers

	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	log.Debug("service login", req.URL.String())
	resp, err := ma.client.Do(req)
	if err != nil {
		log.Error("http do request error", err)
		return nil, err
	}
	defer resp.Body.Close()
	log.Debug("service login return", resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	log.Debug("body", string(body))
	var jsonResponse loginResp
	err = json.Unmarshal(stripStart(body), &jsonResponse)
	if err != nil {
		log.Error("json unmarshal error", err, string(body))
		return nil, err
	}
	log.Debug("service login success", jsonResponse)
	return &jsonResponse, nil
}

func secureUrl(location, ssecurity string, nonce int64) string {
	nsec := fmt.Sprintf("nonce=%d&%s", nonce, ssecurity)
	sum := sha1.Sum([]byte(nsec))
	clientSign := base64.StdEncoding.EncodeToString(sum[:])
	es := url.QueryEscape(clientSign)
	//es = strings.ReplaceAll(es, "%2F", "/")
	requestUrl := fmt.Sprintf("%s&clientSign=%s", location, es)
	return requestUrl
}

func (ma *Account) securityTokenService(location, ssecurity string, nonce int64) (string, error) {
	requestUrl := secureUrl(location, ssecurity, nonce)
	log.Debug("securityTokenService", requestUrl)
	req, _ := http.NewRequest(http.MethodGet, requestUrl, nil)
	headers := http.Header{
		"User-Agent": []string{ma.userAgent()},
	}
	req.Header = headers

	resp, err := ma.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	cookies := resp.Cookies()
	var serviceToken string

	for _, cookie := range cookies {
		if cookie.Name == "serviceToken" {
			serviceToken = cookie.Value
			break
		}
	}

	if serviceToken == "" {
		body, _ := io.ReadAll(resp.Body)
		return "", errors.New(string(body))
	}

	return serviceToken, nil
}

type DataCb func(tokens *Tokens, cookie map[string]string) url.Values

func (ma *Account) NewRequest(sid, u string, data url.Values, cb DataCb, headers http.Header) *http.Request {
	var req *http.Request
	var body io.Reader
	cookies := []*http.Cookie{
		{Name: "userId", Value: ma.token.UserId},
		{Name: "serviceToken", Value: ma.token.Sids[sid].ServiceToken},
	}
	//fmt.Println("tokens", ma.token)

	method := http.MethodGet
	if data != nil || cb != nil {
		var vals url.Values
		if cb != nil {
			var cookieMap = make(map[string]string)
			vals = cb(ma.token, cookieMap)
			for k, v := range cookieMap {
				cookies = append(cookies, &http.Cookie{Name: k, Value: v})
			}
		} else if data != nil {
			vals = data
		}
		if vals != nil {
			method = http.MethodPost
			log.Debug("request data", vals.Encode())
			body = strings.NewReader(vals.Encode())
			headers.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	req, _ = http.NewRequest(method, u, body)
	if headers != nil {
		req.Header = headers
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	/*for k, v := range cookies {
		log.Println("request cookie", k, v)
	}*/
	log.Debug("request cookie", cookies)
	return req
}

func (ma *Account) hasSid(sid string) bool {
	if ma.token == nil {
		return false
	}
	t, ok := ma.token.Sids[sid]
	return ok && t.ServiceToken != ""
}

func (ma *Account) Request(sid, u string, data url.Values, cb DataCb, headers http.Header, reLogin bool, output any) error {
	if !ma.hasSid(sid) {
		err := ma.Login(sid)
		if err != nil {
			return err
		}
	}
	log.Debug("request token done")
	req := ma.NewRequest(sid, u, data, cb, headers)
	resp, err := ma.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		type _result struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		log.Debug("response", u, string(data))
		var result _result
		err = json.Unmarshal(data, &result)
		if err != nil {
			return err
		}
		if err != nil {
			return err
		}
		if result.Code == 0 {
			err = json.Unmarshal(data, output)
			return err
		}

		if strings.Contains(strings.ToLower(result.Message), "auth") {
			resp.StatusCode = http.StatusUnauthorized
		}
	}

	if resp.StatusCode == http.StatusUnauthorized && reLogin {
		// 只作废该 sid 的 serviceToken，保留 passToken/ssecurity/nonce，
		// 这样下次 Login 能用 passToken 静默续期，而不是被迫重新扫码。
		if ma.token != nil {
			if t, ok := ma.token.Sids[sid]; ok {
				t.ServiceToken = ""
				ma.token.Sids[sid] = t
			}
		}
		ma.saveToken()
		return ma.Request(sid, u, data, cb, headers, false, output)
	}

	body, _ := io.ReadAll(resp.Body)
	return errors.New(fmt.Sprintf("Error %s: %s", u, string(body)))
}

const UA = "APP/com.xiaomi.mihome APPV/6.0.103 iosPassportSDK/3.9.0 iOS/14.4 miHSTS"
