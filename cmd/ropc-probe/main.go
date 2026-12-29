// Command ropc-probe tests a single account without creating a server or token store.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
	"m365-copilot2api/internal/outbound"
	"m365-copilot2api/internal/web"
)

func main() {
	pkce := flag.Bool("pkce", false, "通过浏览器登录，单独验证同一客户端的 PKCE 授权")
	models := flag.Bool("models", false, "仅查询账号的模型选择器")
	modelsHAR := flag.String("models-har", "", "离线检查浏览器导出的 HAR，仅输出模型选择器诊断")
	authOnly := flag.Bool("auth-only", false, "只验证授权，不发送消息")
	flag.Parse()
	log.SetOutput(io.Discard) // Never print upstream frames or WebSocket URLs.
	if *modelsHAR != "" {
		if *pkce || *models || *authOnly || flag.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "--models-har 必须单独使用")
			os.Exit(1)
		}
		if err := inspectModelHAR(*modelsHAR, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	fd := int(os.Stdin.Fd())
	if flag.NArg() != 0 || !term.IsTerminal(fd) {
		fmt.Fprintln(os.Stderr, "请在交互式终端运行，账号和密码不能通过参数或管道传入。")
		os.Exit(1)
	}
	if err := outbound.ConfigureFromEnv(); err != nil {
		fmt.Fprintln(os.Stderr, "出站代理配置无效。")
		os.Exit(1)
	}
	var tok auth.TokenSet
	var err error
	if *pkce {
		tok, err = browserLogin(fd)
	} else {
		tok, err = passwordLogin(fd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "授权失败：", err)
		os.Exit(2)
	}
	if tok.RefreshToken == "" {
		fmt.Println("授权成功，未返回刷新令牌。")
	} else {
		fmt.Println("授权成功，已返回刷新令牌。")
	}
	if *models {
		if tok.RefreshToken == "" {
			fmt.Fprintln(os.Stderr, "无法查询模型：未返回刷新令牌")
			os.Exit(4)
		}
		hc := *outbound.HTTPClient()
		hc.Timeout = 30 * time.Second
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client := web.NewM365CloudClientWithHTTP(auth.ClientID(), tok.TenantID, tok.RefreshToken, &hc)
		tones, err := client.DiscoverTones()
		if err != nil {
			fmt.Fprintln(os.Stderr, "模型选择器查询失败：", err)
			os.Exit(4)
		}
		fmt.Println("模型选择器返回的上游 ID：")
		for _, tone := range tones {
			fmt.Println("  " + tone)
		}
		return
	}
	if *authOnly {
		return
	}
	fmt.Println("正在用本次授权的账号发送一条测试消息…")
	if err := probe(tok, chathub.NewClient().Chat); err != nil {
		fmt.Fprintln(os.Stderr, "对话未通过：", err)
		os.Exit(3)
	}
	fmt.Println("对话成功，Copilot 回复 PONG")
}

func passwordLogin(fd int) (auth.TokenSet, error) {
	fmt.Print("子账号登录名（UPN）：")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	user := strings.TrimSpace(line)
	if err != nil || !strings.Contains(user, "@") {
		return auth.TokenSet{}, errors.New("请输入完整的工作或学校账号。")
	}
	fmt.Print("密码（输入时不显示）：")
	password, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil || len(password) == 0 {
		return auth.TokenSet{}, errors.New("未读取到密码，已取消。")
	}
	fmt.Println("正在请求 Microsoft 登录…")
	tok, err := auth.ROPC(user, string(password))
	clear(password)
	if err != nil {
		var oauth *auth.OAuthError
		if errors.As(err, &oauth) && oauth.AADSTS == "AADSTS7000218" {
			return auth.TokenSet{}, errors.New(diagnostic(err) + "可加 --pkce 通过浏览器做对照测试。")
		}
		return auth.TokenSet{}, errors.New(diagnostic(err))
	}
	return tok, nil
}

type chatFunc func(context.Context, chathub.Account, chathub.Request) (chathub.Result, error)

func probe(tok auth.TokenSet, chat chatFunc) error {
	if tok.AccessToken == "" || tok.HomeOID == "" || tok.TenantID == "" {
		return errors.New("缺少访问令牌、oid 或 tid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	acc := chathub.Account{AccessToken: tok.AccessToken, OID: tok.HomeOID, TID: tok.TenantID}
	reply, err := chat(ctx, acc, chathub.Request{
		Text: "Reply with exactly PONG.", Started: true, DisableMemory: true,
		DisableWebSearch: true, DisableCodeInterpreter: true,
	})
	if err != nil {
		return errors.New(diagnostic(err))
	}
	if !strings.EqualFold(strings.Trim(reply.Text, " \t\n\r*_\x60.!。！"), "PONG") {
		return errors.New("未收到预期的 PONG 回复")
	}
	return nil
}

// Raw transport errors may contain an access_token in the query string.
func diagnostic(err error) string {
	var oauth *auth.OAuthError
	var dial *chathub.DialError
	var dns *net.DNSError
	var network net.Error
	switch {
	case errors.As(err, &oauth):
		if oauth.AADSTS == "AADSTS7000218" {
			return oauth.Error() + "。微软要求该应用提供客户端凭据，无法据此判断用户密码是否正确。"
		}
		return oauth.Error()
	case errors.As(err, &dial) && dial.Status != 0:
		return fmt.Sprintf("ChatHub HTTP %d", dial.Status)
	case errors.As(err, &dns):
		return "DNS 解析失败"
	case errors.As(err, &network) && network.Timeout():
		return "请求超时"
	case errors.As(err, &dial) && dial.Kind != "":
		return dial.Kind
	case errors.Is(err, chathub.ErrRateLimitNotice):
		return "账号已限流"
	case errors.Is(err, chathub.ErrEmptyCompletion):
		return "Copilot 返回空消息"
	default:
		return fmt.Sprintf("请求未完成（%T），请检查网络和授权配置", err)
	}
}
