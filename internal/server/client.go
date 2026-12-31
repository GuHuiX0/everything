package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/GuHuiX0/everything/internal/engine"
	"github.com/GuHuiX0/everything/internal/search"
)

// Client sends requests to the server of another process. It is a Backend.
type Client struct {
	info info
	http http.Client
}

// Dial connects to the server that was started for a data directory. It fails if
// there is none, or if it does not answer. As the file with its address may have
// been left behind by a process that was killed, ask engine.Running first:
// Windows takes a second or two to find out that nobody is listening on a port.
func Dial(ctx context.Context, dataDir string) (*Client, error) {
	b, err := os.ReadFile(infoPath(dataDir))
	if err != nil {
		return nil, err
	}
	c := &Client{}
	if err := json.Unmarshal(b, &c.info); err != nil {
		return nil, fmt.Errorf("%s: %w", infoPath(dataDir), err)
	}
	c.http.Transport = &http.Transport{
		// Nothing leaves this machine, whatever the proxy settings are.
		Proxy:       nil,
		DialContext: (&net.Dialer{Timeout: time.Second}).DialContext,
	}
	if _, err := c.Status(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// URL is the address of the search page.
func (c *Client) URL() string { return "http://" + c.info.Addr + "/#" + c.info.Token }

// Search implements Backend.
func (c *Client) Search(ctx context.Context, query string, opt search.Options) (res search.Result, err error) {
	v := url.Values{"q": {query}}
	switch {
	case opt.Limit == math.MaxInt:
		v.Set("limit", "0")
	case opt.Limit > 0:
		v.Set("limit", strconv.Itoa(opt.Limit))
	}
	for name, kind := range kinds {
		if kind == opt.Kind && name != "" {
			v.Set("kind", name)
		}
	}
	if opt.NoFuzzy {
		v.Set("exact", "1")
	}
	err = c.get(ctx, "/api/search?"+v.Encode(), &res)
	return res, err
}

// Status implements Backend.
func (c *Client) Status(ctx context.Context) (s engine.Status, err error) {
	err = c.get(ctx, "/api/status", &s)
	return s, err
}

func (c *Client) get(ctx context.Context, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.info.Addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.info.Token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	d := json.NewDecoder(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var f failure
		if d.Decode(&f) != nil || f.Error == "" {
			f.Error = resp.Status
		}
		return errors.New(f.Error)
	}
	return d.Decode(v)
}
