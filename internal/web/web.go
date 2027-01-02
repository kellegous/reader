package web

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	_ "embed"

	"connectrpc.com/connect"
	"github.com/kellegous/glue/fn"
	slogging "github.com/kellegous/glue/logging/slog"
	"github.com/kellegous/glue/metrics"
	"miniflux.app/v2/client"

	"github.com/kellegous/reader"
	"github.com/kellegous/reader/internal/datauri"
	"github.com/kellegous/reader/internal/miniflux"
	"github.com/kellegous/reader/reader_connect"
)

const rpcPrefix = "/rpc"

//go:embed tx.png
var emptyIcon []byte

// TODO(kellegous): consolidate these args into a single options
// struct.
func Serve(
	ctx context.Context,
	l net.Listener,
	ms *miniflux.Server,
	assets http.Handler,
	headers map[string]string,
	api *client.Client,
	cfg *reader.Config,
) error {
	beURL, err := url.Parse(ms.BaseURL())
	if err != nil {
		return err
	}

	m := http.NewServeMux()

	m.Handle("/", newMinifluxProxy(beURL, headers))
	path, handler := reader_connect.NewReaderHandler(&rpc{
		client: api,
		cfg:    cfg,
	}, connect.WithInterceptors(metrics.ForRPC()))
	m.Handle(rpcPrefix+path, http.StripPrefix(rpcPrefix, handler))

	// NOTE(kellegous):
	// when using a auth_proxy_header, miniflux only uses that to create
	// a new session (if there isn't one already). New sessions are created
	// by the / path. We highjack that path to redirect it to /ui/ which means
	// we break authentication for miniflux. This creates an endpoint that can
	// be called by /ui/ to ensure there is a valid session. The http handler
	// simple requests the / path from miniflux and returns the set-cookie
	// headers that are needed to refresh authentication.
	m.Handle("/refresh-session", newSessionRefresher(beURL, headers))
	m.Handle("/ui/", assets)
	m.Handle("/ui/icon/", http.StripPrefix("/ui/icon", newFeedIconProxy(api)))

	server := &http.Server{
		Handler: metrics.ForHTTP(m),
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}
	return server.Serve(l)
}

func newFeedIconProxy(c *client.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		feedID, err := strconv.ParseInt(path, 10, 64)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		icon, err := c.FeedIconContext(ctx, feedID)
		if errors.Is(err, client.ErrNotFound) {
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(emptyIcon); err != nil {
				slogging.Get(ctx).ErrorContext(ctx, "failed to write empty icon", slog.Any("error", err))
				return
			}
			return
		} else if errors.Is(err, client.ErrForbidden) || errors.Is(err, client.ErrNotAuthorized) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		uri, err := datauri.Parse(icon.Data)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", uri.MediaType)
		if _, err := w.Write(uri.Data); err != nil {
			slogging.Get(ctx).ErrorContext(ctx, "failed to write icon", slog.Any("error", err))
			return
		}
	})
}

func newMinifluxProxy(beURL *url.URL, headers map[string]string) http.Handler {
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(beURL)
			pr.SetXForwarded()
			for k, v := range headers {
				pr.Out.Header.Add(k, v)
			}
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/ui/", http.StatusTemporaryRedirect)
			return
		}
		p.ServeHTTP(w, r)
	})
}

func newSessionRefresher(beURL *url.URL, headers map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, beURL.String(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for k, v := range headers {
			req.Header.Add(k, v)
		}

		// We need a client that doesn't follow redirects because we just need
		// to return the cookies that come back in the first redirect response.
		client := &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}

		res, err := client.Do(req) //nolint:bodyclose // fn.WithAbandon closes the response body.
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer fn.WithAbandon(res.Body.Close)

		if res.StatusCode >= http.StatusBadRequest {
			http.Error(w, res.Status, res.StatusCode)
			return
		}

		// the response will contain the session and user cookies that
		// are needed to refresh authentication.
		for k, v := range res.Header {
			for _, vv := range v {
				w.Header().Add(k, vv)
			}
		}

		w.WriteHeader(http.StatusNoContent)
	})
}
