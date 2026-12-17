package utility

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"kano/internal/bot"
	"kano/internal/platform"
)

func registerRedirect(r *bot.Router) {
	safeHTTP := platform.NewSafeHTTPClient(10 * time.Second)

	r.RegisterCommand(bot.Command{
		Name:        "redirect",
		Aliases:     []string{"r", "getredir", "getloc"},
		Category:    "Utilitas",
		Summary:     "Periksa tujuan redirect satu langkah dari suatu URL",
		Usage:       "{prefix}redirect <url>",
		Description: "Memeriksa header HTTP `Location` satu langkah dari URL `http://` atau `https://` tanpa mengikuti redirect secara otomatis. Alamat lokal/privat otomatis diblokir.",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run: func(ctx context.Context, c *bot.Context) error {
			fields := strings.Fields(c.Cmd.RawArgs)
			if len(fields) == 0 {
				_, _ = c.QuoteReplyf(ctx, "Penggunaan: `%sredirect <url>`", c.Cmd.Prefix)
				return nil
			}
			rawURL := fields[0]
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				_, _ = c.QuoteReply(ctx, "URL tidak valid. Pastikan diawali dengan `http://` atau `https://`.")
				return nil
			}

			resp, err := probeRedirect(ctx, safeHTTP, u.String())
			if err != nil {
				if errors.Is(err, platform.ErrBlockedAddress) {
					_, _ = c.QuoteReply(ctx, "URL mengarah ke alamat jaringan privat/lokal dan diblokir demi keamanan.")
					return nil
				}
				c.Log.Warn("gagal memeriksa redirect", "url", rawURL, "err", err)
				_, _ = c.QuoteReply(ctx, "Gagal menghubungi URL tujuan. Pastikan alamat dapat diakses dan coba lagi.")
				return nil
			}
			defer resp.Body.Close()

			loc := resp.Header.Get("Location")
			if loc == "" {
				_, err = c.QuoteReplyf(ctx, "Tidak ada redirect ditemukan (status HTTP %d).", resp.StatusCode)
				return err
			}

			// Resolve relative Location headers against the request URL.
			if parsedLoc, perr := url.Parse(loc); perr == nil {
				loc = u.ResolveReference(parsedLoc).String()
			}
			_, err = c.QuoteReplyf(ctx, "*Redirect (%d):*\n%s", resp.StatusCode, loc)
			return err
		},
	})
}

func probeRedirect(ctx context.Context, cli *http.Client, targetURL string) (*http.Response, error) {
	do := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", platform.UserAgent)
		return cli.Do(req)
	}

	resp, err := do(http.MethodHead)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		_ = resp.Body.Close()
		resp, err = do(http.MethodGet)
		if err != nil {
			return nil, err
		}
	}
	if resp == nil {
		return nil, fmt.Errorf("respons kosong")
	}
	return resp, nil
}
