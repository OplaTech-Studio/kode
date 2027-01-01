package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// reachTime is how long the address that people open may take to answer.
const reachTime = 8 * time.Second

// Reach asks address, the one that people open, for the page. secure reports that something
// answers there over HTTPS, and err why that is not this kode.
func (s *Server) Reach(ctx context.Context, address string) (secure bool, err error) {
	o, err := parseOrigin(address)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, reachTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.String()+"/api/door", nil)
	if err != nil {
		return false, err
	}
	res, err := s.opts.Client.Do(req)
	if failed, ok := errors.AsType[*url.Error](err); ok {
		return false, failed.Err
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = res.Body.Close() }()
	secure = o.secure()
	var said doorSays
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	switch {
	case err != nil:
		return secure, err
	case res.StatusCode != http.StatusOK:
		return secure, notHere(res.StatusCode)
	case json.Unmarshal(body, &said) != nil || said.Here == "":
		return secure, errors.New("something else answers there")
	case said.Here != s.self:
		return secure, errors.New("another kode answers there")
	}
	return secure, nil
}

func notHere(status int) error {
	switch status {
	case http.StatusMisdirectedRequest:
		return errors.New("it does not say under which name it was opened: have it pass the Host header on")
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("it finds nothing behind it (HTTP %d)", status)
	}
	return fmt.Errorf("something else answers there (HTTP %d)", status)
}
