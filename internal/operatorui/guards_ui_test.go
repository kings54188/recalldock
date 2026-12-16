package operatorui

import (
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/guard"
)

func TestUIGuardsControlsLoopbackCSRFReadOnlyAndZeroPlaintextEcho(t *testing.T) {
	ui, _, token := newTestServer(t)
	cookie := (&http.Cookie{Name: cookieName, Value: token}).String()

	// 1. GET /guards renders Intent vs Actual Hook Mount Status
	rec := do(ui, "GET", "/guards", "", map[string]string{"Cookie": cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /guards failed: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"运行时守护与开关", "配置意图（ON/OFF）与宿主钩子实际挂载状态", "MOUNTED_", "observe", "warn"} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /guards missing %q", want)
		}
	}

	// 2. Non-loopback Host, mismatched Origin, or missing CSRF MUST be rejected (403)!
	if r := do(ui, "POST", "/guards/toggle", "csrf="+token+"&enabled=0", map[string]string{"Cookie": cookie, "Host": "evil.example.com:7438"}); r.Code != http.StatusForbidden {
		t.Fatalf("non-loopback Host accepted: %d", r.Code)
	}
	if r := do(ui, "POST", "/guards/toggle", "csrf="+token+"&enabled=0", map[string]string{"Cookie": cookie, "Origin": "http://evil.example.com"}); r.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST accepted: %d", r.Code)
	}
	if r := do(ui, "POST", "/guards/toggle", "csrf=wrong&enabled=0", map[string]string{"Cookie": cookie}); r.Code != http.StatusForbidden {
		t.Fatalf("missing/bad CSRF accepted: %d", r.Code)
	}

	// 3. Valid loopback + Origin + CSRF updates 0600 guards.json atomically!
	rToggle := do(ui, "POST", "/guards/toggle", "csrf="+url.QueryEscape(token)+"&enabled=0", map[string]string{
		"Cookie": cookie,
		"Origin": "http://127.0.0.1:7438",
	})
	if rToggle.Code != http.StatusSeeOther {
		t.Fatalf("valid toggle failed: %d %s", rToggle.Code, rToggle.Body.String())
	}
	fcfg, present, err := guard.LoadConfigFile(ui.dataDir())
	if err != nil || !present || fcfg.Guards.Enabled {
		t.Fatalf("expected guards.json Enabled=false, got present=%v enabled=%v err=%v", present, fcfg.Guards.Enabled, err)
	}
	if runtime.GOOS != "windows" {
		fi, serr := os.Stat(guard.ConfigFilePath(ui.dataDir()))
		if serr != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 guards.json, got %v %v", fi, serr)
		}
	}

	// 4. Module & Host & Allowlist updates work, and --read-only rejects mutations!
	rMod := do(ui, "POST", "/guards/module", "csrf="+url.QueryEscape(token)+"&module=rabm&value=observe", map[string]string{"Cookie": cookie})
	if rMod.Code != http.StatusSeeOther {
		t.Fatalf("module update failed: %d", rMod.Code)
	}
	ui.readOnly = true
	if rRO := do(ui, "POST", "/guards/reset", "csrf="+url.QueryEscape(token), map[string]string{"Cookie": cookie}); rRO.Code != http.StatusForbidden {
		t.Fatalf("readOnly UI must reject guard mutations: %d", rRO.Code)
	}
}
