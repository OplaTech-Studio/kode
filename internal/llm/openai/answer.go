package openai

import "encoding/json"

// deltaText is the text of a delta. Mistral sends a list of chunks while its model thinks, and
// what it thought in a list inside that: https://docs.mistral.ai/capabilities/reasoning.
type deltaText struct{ text, thinking string }

func (d *deltaText) UnmarshalJSON(raw []byte) error {
	if raw[0] != '[' {
		return json.Unmarshal(raw, &d.text)
	}
	var chunks []struct {
		Text     string    `json:"text"`
		Thinking deltaText `json:"thinking"`
	}
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return err
	}
	for _, c := range chunks {
		d.text += c.Text
		d.thinking += c.Thinking.text
	}
	return nil
}
