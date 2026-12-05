package status

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"time"
)

//go:embed page.html
var pageFS embed.FS

var funcs = template.FuncMap{
	"t": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.Format("02.01.2006 15:04:05")
	},
	"tp": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "—"
		}
		return t.Format("02.01.2006 15:04:05")
	},
	"dur": func(d time.Duration) string {
		if d >= time.Minute && d%time.Minute == 0 {
			return fmt.Sprintf("%d мин", int(d/time.Minute))
		}
		if d < time.Second {
			return fmt.Sprintf("%d мс", d.Milliseconds())
		}
		return fmt.Sprintf("%.1f с", d.Seconds())
	},
	"n": func(p *int) string {
		if p == nil {
			return "—"
		}
		return fmt.Sprint(*p)
	},
	"pct": func(f float64) string { return fmt.Sprintf("%.0f%%", f*100) },
	"outcome": func(o string) string {
		return map[string]string{
			OutcomeOK:      "успешно",
			OutcomePartial: "частично: есть ошибки",
			OutcomeFile:    "файл недоступен — WB не трогали",
			OutcomeConfirm: "ждёт подтверждения",
			OutcomeDryRun:  "пробный режим",
			OutcomeWB:      "ошибка WB",
		}[o]
	},
	"mode": func(m string) string {
		return map[string]string{"reconcile": "сверка с WB", "incremental": "только изменения"}[m]
	},
	"stage": func(s string) string {
		return map[string]string{"file": "файл", "catalog": "каталог", "send": "отправка", "verify": "проверка", "orders": "задания"}[s]
	},
}

var page = template.Must(template.New("page.html").Funcs(funcs).ParseFS(pageFS, "page.html"))

// Actions are the buttons of the page.
type Actions struct {
	Confirm func() // approve a held-back mass change and run a pass
	RunNow  func() // run a pass now
}

// Handler serves the status page, /api/status, /healthz and the buttons.
func Handler(store *Board, act Actions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		snap := store.Snapshot()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(w, snap); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(store.Snapshot())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	button := func(f func()) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !sameOrigin(r) {
				http.Error(w, "запрос с чужой страницы отклонён", http.StatusForbidden)
				return
			}
			if f != nil {
				f()
			}
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
	}
	mux.HandleFunc("POST /confirm", button(act.Confirm))
	mux.HandleFunc("POST /run", button(act.RunNow))
	return mux
}

// sameOrigin blocks buttons pressed from another site (CSRF): browsers send
// Origin with cross-site POSTs.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}
