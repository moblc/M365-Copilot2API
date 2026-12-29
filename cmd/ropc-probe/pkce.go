package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"golang.org/x/term"

	"m365-copilot2api/internal/auth"
)

// Keep the verifier local to this invocation. No gateway, token store or listener.
func browserLogin(fd int) (auth.TokenSet, error) {
	verifier, err := auth.Verifier()
	if err != nil {
		return auth.TokenSet{}, errors.New("无法初始化 PKCE")
	}
	state, err := auth.Verifier()
	if err != nil {
		return auth.TokenSet{}, errors.New("无法创建随机 state")
	}
	redirect := auth.RedirectURI()
	link := auth.AuthorizationURL(auth.AuthorizeEndpoint(), auth.ClientID(), redirect, state, auth.Challenge(verifier), auth.Scope())
	fmt.Println("请在浏览器中打开下方地址，选择要测试的子账号，在微软页面登录。")
	fmt.Println(link + "&prompt=select_account")
	fmt.Println("登录后即使页面空白，也请复制地址栏中包含 code 和 state 的完整网址。")
	raw, err := readCallback(fd)
	if err != nil || len(raw) == 0 {
		return auth.TokenSet{}, errors.New("未读取到回调地址")
	}
	code, err := callbackCode(strings.TrimSpace(raw), redirect, state)
	if err != nil {
		return auth.TokenSet{}, err
	}
	tok, err := auth.ExchangeCode(code, verifier, redirect)
	if err != nil {
		return auth.TokenSet{}, errors.New(diagnostic(err))
	}
	return tok, nil
}

// macOS canonical input can truncate long redirect URLs. Read without echo
// in raw mode and restore the terminal before making any network requests.
func readCallback(fd int) (string, error) {
	old, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, old)
	tty := struct {
		io.Reader
		io.Writer
	}{os.Stdin, os.Stdout}
	return term.NewTerminal(tty, "").ReadPassword("仅粘贴到此终端（输入隐藏，请勿分享）：")
}

func callbackCode(raw, redirect, state string) (string, error) {
	want, err := url.Parse(redirect)
	if err != nil || !want.IsAbs() || want.Host == "" || want.User != nil {
		return "", errors.New("回调配置无效")
	}
	got, err := url.Parse(raw)
	if err != nil || got.Scheme != want.Scheme || !strings.EqualFold(got.Host, want.Host) ||
		got.EscapedPath() != want.EscapedPath() || got.User != nil || got.Fragment != "" {
		return "", errors.New("回调地址不匹配，请复制登录完成后的完整网址")
	}
	q, err := url.ParseQuery(got.RawQuery)
	if err != nil || state == "" || len(q["state"]) != 1 || q.Get("state") != state {
		return "", errors.New("回调 state 不匹配，请使用本次命令生成的登录链接")
	}
	if q.Has("error") || len(q["code"]) != 1 || q.Get("code") == "" {
		return "", errors.New("微软未返回有效授权码，请检查浏览器中的授权结果")
	}
	return q.Get("code"), nil
}
