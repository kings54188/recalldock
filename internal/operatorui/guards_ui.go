package operatorui

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/privacy"
)

type guardsView struct {
	ConfigPath        string
	ConfigPresent     bool
	ConfigLoadError   string
	MasterEnabled     bool
	MasterSource      string
	EnvOverrideActive bool
	FileCfg           guard.GuardsFileConfig
	Effective         guard.EffectiveConfig
	HostMounts        []guard.HostMountStatus
	Coverage          []privacy.CoverageRow
	HostRows          []hostOverrideRow
}

type hostOverrideRow struct {
	Host       string
	RABM       string
	Continuity string
	Privacy    string
}

func (s *Server) dataDir() string {
	if id, err := s.store.Identity(); err == nil && strings.TrimSpace(id.DataDir) != "" {
		return id.DataDir
	}
	return ""
}

func (s *Server) handleGuards(w http.ResponseWriter, r *http.Request) {
	data := s.newPage(r, "守护与开关", "guards")
	switch r.URL.Query().Get("msg") {
	case "guards_saved":
		data.Notice = "已原子更新守护配置（0600 权限）。核心项目隔离、tiered-v4 准入、Work CAS 与 Gateway strict 授权不受开关影响。"
	case "guards_reset":
		data.Notice = "已恢复推荐默认守护配置。"
	}
	data.Guards = s.buildGuardsView()
	s.render(w, http.StatusOK, data)
}

func (s *Server) buildGuardsView() *guardsView {
	dd := s.dataDir()
	fcfg, present, loadErr := guard.LoadConfigFile(dd)
	cwd, _ := os.Getwd()
	eff := guard.ResolveEffective(dd, "", cwd)
	home, _ := os.UserHomeDir()
	mounts := guard.InspectHostHookMounts(home, dd, cwd)

	envActive := eff.MasterSource == "env"
	for _, src := range eff.ModuleSources {
		if strings.HasPrefix(src, "env") {
			envActive = true
			break
		}
	}

	hostsOrder := []string{"dsh", "antigravity", "claude-code", "codex", "gateway"}
	rows := make([]hostOverrideRow, 0, len(hostsOrder))
	for _, h := range hostsOrder {
		ov := fcfg.Guards.Hosts[h]
		rows = append(rows, hostOverrideRow{
			Host:       h,
			RABM:       ov.RABM,
			Continuity: ov.Continuity,
			Privacy:    ov.Privacy,
		})
	}

	var loadErrStr string
	if loadErr != nil {
		loadErrStr = loadErr.Error()
	}
	return &guardsView{
		ConfigPath:        guard.ConfigFilePath(dd),
		ConfigPresent:     present,
		ConfigLoadError:   loadErrStr,
		MasterEnabled:     eff.MasterEnabled,
		MasterSource:      eff.MasterSource,
		EnvOverrideActive: envActive,
		FileCfg:           fcfg,
		Effective:         eff,
		HostMounts:        mounts,
		Coverage:          privacy.VerifiedHostCoverageMatrix(),
		HostRows:          rows,
	}
}

func (s *Server) handleGuardsToggle(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyDenial(w, r, "guards", "守护与开关") {
		return
	}
	if !s.validMutation(r) {
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	dd := s.dataDir()
	fcfg, _, err := guard.LoadConfigFile(dd)
	if err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	state := strings.ToLower(strings.TrimSpace(r.FormValue("enabled")))
	fcfg.Guards.Enabled = (state == "1" || state == "true" || state == "on")
	if err := guard.SaveConfigFile(dd, fcfg); err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusInternalServerError, err)
		return
	}
	http.Redirect(w, r, "/guards?msg=guards_saved", http.StatusSeeOther)
}

func (s *Server) handleGuardsModule(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyDenial(w, r, "guards", "守护与开关") {
		return
	}
	if !s.validMutation(r) {
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	dd := s.dataDir()
	fcfg, _, err := guard.LoadConfigFile(dd)
	if err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	mod := strings.ToLower(strings.TrimSpace(r.FormValue("module")))
	val := strings.ToLower(strings.TrimSpace(r.FormValue("value")))

	switch mod {
	case "rabm":
		if val == "off" {
			fcfg.Guards.Modules.RABM.Enabled = false
		} else {
			fcfg.Guards.Modules.RABM.Enabled = true
			fcfg.Guards.Modules.RABM.Mode = val
		}
	case "continuity":
		if val == "off" {
			fcfg.Guards.Modules.Continuity.Enabled = false
		} else {
			fcfg.Guards.Modules.Continuity.Enabled = true
			fcfg.Guards.Modules.Continuity.Mode = val
		}
	case "privacy":
		if val == "off" {
			fcfg.Guards.Modules.Privacy.Enabled = false
		} else {
			fcfg.Guards.Modules.Privacy.Enabled = true
			fcfg.Guards.Modules.Privacy.Mode = val
		}
	case "verifier":
		fcfg.Guards.Modules.Verifier.Enabled = (val == "on" || val == "true" || val == "1")
	case "retry":
		fcfg.Guards.Modules.Retry.Enabled = (val == "on" || val == "true" || val == "1")
	default:
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, errors.New("未知守护模块"))
		return
	}
	if err := guard.SaveConfigFile(dd, fcfg); err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	http.Redirect(w, r, "/guards?msg=guards_saved", http.StatusSeeOther)
}

func (s *Server) handleGuardsHost(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyDenial(w, r, "guards", "守护与开关") {
		return
	}
	if !s.validMutation(r) {
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	host := strings.ToLower(strings.TrimSpace(r.FormValue("host")))
	switch host {
	case "dsh", "antigravity", "claude-code", "codex", "gateway":
	default:
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, errors.New("不支持的宿主标识"))
		return
	}
	dd := s.dataDir()
	fcfg, _, err := guard.LoadConfigFile(dd)
	if err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	if fcfg.Guards.Hosts == nil {
		fcfg.Guards.Hosts = map[string]guard.HostGuardOverride{}
	}
	ov := fcfg.Guards.Hosts[host]
	ov.RABM = strings.ToLower(strings.TrimSpace(r.FormValue("rabm")))
	ov.Continuity = strings.ToLower(strings.TrimSpace(r.FormValue("continuity")))
	ov.Privacy = strings.ToLower(strings.TrimSpace(r.FormValue("privacy")))
	if ov.RABM == "" && ov.Continuity == "" && ov.Privacy == "" && ov.Enabled == nil && ov.Verifier == nil && ov.Retry == nil {
		delete(fcfg.Guards.Hosts, host)
	} else {
		fcfg.Guards.Hosts[host] = ov
	}
	if err := guard.SaveConfigFile(dd, fcfg); err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	http.Redirect(w, r, "/guards?msg=guards_saved", http.StatusSeeOther)
}

func (s *Server) handleGuardsAllowlist(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyDenial(w, r, "guards", "守护与开关") {
		return
	}
	if !s.validMutation(r) {
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	action := strings.ToLower(strings.TrimSpace(r.FormValue("action")))
	val := strings.TrimSpace(r.FormValue("value"))
	if val == "" || len(val) > 160 {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, errors.New("白名单项不能为空且长度不超过 160 字符"))
		return
	}
	dd := s.dataDir()
	fcfg, _, err := guard.LoadConfigFile(dd)
	if err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}

	addUnique := func(items []string, item string) []string {
		for _, x := range items {
			if x == item {
				return items
			}
		}
		return append(items, item)
	}
	removeItem := func(items []string, item string) []string {
		out := make([]string, 0, len(items))
		for _, x := range items {
			if x != item {
				out = append(out, x)
			}
		}
		return out
	}

	switch action {
	case "add_path":
		fcfg.Guards.PrivacyAllowlist.Paths = addUnique(fcfg.Guards.PrivacyAllowlist.Paths, val)
	case "remove_path":
		fcfg.Guards.PrivacyAllowlist.Paths = removeItem(fcfg.Guards.PrivacyAllowlist.Paths, val)
	case "add_prefix":
		fcfg.Guards.PrivacyAllowlist.Prefixes = addUnique(fcfg.Guards.PrivacyAllowlist.Prefixes, val)
	case "remove_prefix":
		fcfg.Guards.PrivacyAllowlist.Prefixes = removeItem(fcfg.Guards.PrivacyAllowlist.Prefixes, val)
	default:
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, errors.New("无效的白名单操作"))
		return
	}
	if err := guard.SaveConfigFile(dd, fcfg); err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusBadRequest, err)
		return
	}
	http.Redirect(w, r, "/guards?msg=guards_saved", http.StatusSeeOther)
}

func (s *Server) handleGuardsReset(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyDenial(w, r, "guards", "守护与开关") {
		return
	}
	if !s.validMutation(r) {
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	if err := guard.SaveConfigFile(s.dataDir(), guard.DefaultFileConfig()); err != nil {
		s.renderError(w, r, "guards", "守护与开关", http.StatusInternalServerError, err)
		return
	}
	http.Redirect(w, r, "/guards?msg=guards_reset", http.StatusSeeOther)
}
