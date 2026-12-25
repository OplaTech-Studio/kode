package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Balance asks DeepSeek for the money left on the account of the key. It is
// "" for the other providers, which have no common way to ask.
// https://api-docs.deepseek.com/api/get-user-balance, read on 2026-12-25.
func (c *Client) Balance(ctx context.Context) (string, error) {
	if !c.isDeepSeek() {
		return "", nil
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
