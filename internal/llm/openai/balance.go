package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Balance asks for the money that is left with the key: DeepSeek, and gateways
// made with New API. It is "" for the other providers, which have no common way
// to ask.
// https://api-docs.deepseek.com/api/get-user-balance, read on 2026-12-25.
func (c *Client) Balance(ctx context.Context) (string, error) {
	if !c.isDeepSeek() {
		return c.gatewayBalance(ctx), nil
	}
	const path = "/user/balance"
	base := strings.TrimSuffix(c.endpoint.BaseURL, "/v1") // a second base URL, for the calls OpenAI has too
	data, err := c.endpoint.Get(ctx, path, base+path, c.header())
	if err != nil {
		return "", err
	}
	var account struct {
		Infos []struct {
			Currency string      `json:"currency"`
			Total    json.Number `json:"total_balance"` // a string or a number, the documentation has both
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(data, &account); err != nil {
		return "", fmt.Errorf("GET %s: not a balance: %w", path, err)
	}
	var left []string
	for _, info := range account.Infos {
		total, err := info.Total.Float64()
		if err != nil {
			return "", fmt.Errorf("GET %s: not a balance: %w", path, err)
		}
		if info.Currency == "USD" {
			left = append(left, fmt.Sprintf("$%.2f", total))
		} else {
			left = append(left, fmt.Sprintf("%.2f %s", total, info.Currency))
		}
	}
	if len(left) == 0 {
		return "", errors.New("GET " + path + ": no balance in the answer")
	}
	return strings.Join(left, " and "), nil
}

// gatewayBalance is what a gateway made with New API tells about a key, such as
// "$19.46 of $20.00, the key ends 27 Dec 00:36". Any other provider has no such address,
// so an answer that is not understood says nothing about the balance.
func (c *Client) gatewayBalance(ctx context.Context) string {
	base := strings.TrimSuffix(c.endpoint.BaseURL, "/v1")
	var key struct {
		Data struct {
			Granted   float64 `json:"total_granted"`
			Available float64 `json:"total_available"`
			Unlimited bool    `json:"unlimited_quota"`
			Expires   int64   `json:"expires_at"`
		} `json:"data"`
	}
	var gateway struct {
		Data struct {
			Unit float64 `json:"quota_per_unit"` // of a dollar
		} `json:"data"`
	}
	ask := func(path string, answer any) bool {
		data, err := c.endpoint.Get(ctx, path, base+path, c.header())
		return err == nil && json.Unmarshal(data, answer) == nil
	}
	if !ask("/api/usage/token/", &key) || !ask("/api/status", &gateway) {
		return ""
	}
	unit := gateway.Data.Unit
	if unit <= 0 || key.Data.Granted <= 0 || key.Data.Unlimited {
		return ""
	}
	left := fmt.Sprintf("$%.2f of $%.2f", key.Data.Available/unit, key.Data.Granted/unit)
	if key.Data.Expires > 0 {
		left += ", the key ends " + time.Unix(key.Data.Expires, 0).Format("2 Jan 15:04")
	}
	return left
}
