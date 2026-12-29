package config

import "testing"

func TestAnAddressIsTypedAsItIsKnown(t *testing.T) {
	t.Parallel()
	for typed, want := range map[string]string{
		"localhost:11434/v1": "http://localhost:11434/v1", "localhost": "http://localhost", " 127.0.0.1:8000 ": "http://127.0.0.1:8000",
		"[::1]:8000/v1": "http://[::1]:8000/v1", "llm.corp.example/v1": "https://llm.corp.example/v1", "192.0.2.7:8080": "https://192.0.2.7:8080",
		"http://llm.corp.example": "http://llm.corp.example", "https://a.example/v1": "https://a.example/v1", "my provider": "my provider", "abc": "abc", "": "",
	} {
		if got := CompleteURL(typed); got != want {
			t.Errorf("%q is %q, want %q", typed, got, want)
		}
	}
}
