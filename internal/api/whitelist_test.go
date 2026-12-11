package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/turnout-gateway/turnout-gateway/internal/config"
)

func TestWhitelistGetIncludesDirectSuffix(t *testing.T) {
	cfg := &config.Config{}
	cfg.DataPlane.Route.Whitelist = config.WhitelistConfig{
		DomainSuffix: []string{"proxied.example.com"},
		DirectSuffix: []string{"direct.example.com"},
		FakeIPSkip:   []string{"+.direct.example.com"},
	}
	s := &Server{deps: Deps{Cfg: cfg}}
	rec := httptest.NewRecorder()

	s.handleWhitelistGet(rec, httptest.NewRequest("GET", "/api/whitelist", nil))
	if rec.Code != 200 {
		t.Fatalf("GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var dto whitelistDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(dto.DirectSuffix) != 1 || dto.DirectSuffix[0] != "direct.example.com" {
		t.Fatalf("direct_suffix = %v, want [direct.example.com]", dto.DirectSuffix)
	}
	if len(dto.DomainSuffix) != 1 || dto.DomainSuffix[0] != "proxied.example.com" {
		t.Fatalf("domain_suffix = %v, want [proxied.example.com]", dto.DomainSuffix)
	}
}
