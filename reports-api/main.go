package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
)

const reportRole = "prothetic_user"

type claims struct {
	PreferredUsername string `json:"preferred_username"`
	RealmAccess       struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	jwt.RegisteredClaims
}

type row struct {
	ProsthesisID  uint32  `json:"prosthesis_id"`
	SerialNumber  string  `json:"serial_number"`
	Model         string  `json:"model"`
	Day           string  `json:"day"`
	Movements     uint32  `json:"movements"`
	AvgResponseMs float32 `json:"avg_response_ms"`
	P95ResponseMs float32 `json:"p95_response_ms"`
	MinBattery    uint8   `json:"min_battery_pct"`
	Errors        uint32  `json:"errors"`
}

type report struct {
	Username       string `json:"username"`
	CustomerName   string `json:"customer_name,omitempty"`
	From           string `json:"from"`
	To             string `json:"to"`
	ProcessedUntil string `json:"processed_until"`
	Days           []row  `json:"days"`
}

type server struct {
	jwks       keyfunc.Keyfunc
	issuer     string
	audience   string
	clickhouse string
	store      *reportStore
}

func main() {
	jwks, err := keyfunc.NewDefault([]string{env("JWKS_URL",
		"http://keycloak:8080/realms/reports-realm/protocol/openid-connect/certs")})
	if err != nil {
		log.Fatal(err)
	}
	s := &server{
		jwks:       jwks,
		issuer:     env("TOKEN_ISSUER", "http://localhost:8080/realms/reports-realm"),
		audience:   env("TOKEN_AUDIENCE", "reports-api"),
		clickhouse: env("CLICKHOUSE_URL", "http://clickhouse:8123"),
		store:      newReportStore(),
	}
	http.HandleFunc("GET /reports", s.reports)
	addr := env("LISTEN_ADDR", ":8001")
	log.Println("reports-api слушает", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func (s *server) reports(w http.ResponseWriter, r *http.Request) {
	var c claims
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	_, err := jwt.ParseWithClaims(raw, &c, s.jwks.Keyfunc,
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(s.issuer), jwt.WithAudience(s.audience))
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !slices.Contains(c.RealmAccess.Roles, reportRole) || c.PreferredUsername == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	processed, err := s.processedUntil()
	if err != nil {
		log.Println("clickhouse:", err)
		http.Error(w, "reports unavailable", http.StatusServiceUnavailable)
		return
	}
	if processed.IsZero() {
		http.Error(w, "report is not ready yet", http.StatusServiceUnavailable)
		return
	}

	from, to, err := period(r.URL.Query(), processed)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// username берём только из проверенного токена, из запроса его не принимаем
	rep := report{Username: c.PreferredUsername, From: day(from), To: day(to), ProcessedUntil: day(processed), Days: []row{}}
	resp := link{ProcessedUntil: rep.ProcessedUntil, From: rep.From, To: rep.To}
	if requested := r.URL.Query().Get("to"); requested != "" && requested > day(processed) {
		resp.Note = "данные после " + day(processed) + " ещё не обработаны, отчёт обрезан"
	}

	// Готовый отчёт за тот же период и ту же версию витрины уже лежит в S3: в OLAP не ходим
	key := s.store.key(rep)
	resp.Cached, err = s.store.exists(r.Context(), key)
	if err != nil {
		log.Println("s3:", err)
		http.Error(w, "reports unavailable", http.StatusServiceUnavailable)
		return
	}
	if !resp.Cached {
		if err := s.query(&rep, from, to); err != nil {
			log.Println("clickhouse:", err)
			http.Error(w, "reports unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := s.store.put(r.Context(), key, rep); err != nil {
			log.Println("s3:", err)
			http.Error(w, "reports unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	resp.URL = s.store.cdnURL(key)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

type link struct {
	URL            string `json:"url"`
	From           string `json:"from"`
	To             string `json:"to"`
	ProcessedUntil string `json:"processed_until"`
	Cached         bool   `json:"cached"`
	Note           string `json:"note,omitempty"`
}

// period: по умолчанию последние 30 обработанных дней, конец никогда не позже processed_until
func period(q url.Values, processed time.Time) (time.Time, time.Time, error) {
	to := processed
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.DateOnly, v)
		if err != nil {
			return to, to, fmt.Errorf("bad to")
		}
		if t.Before(to) {
			to = t
		}
	}
	from := to.AddDate(0, 0, -29)
	if v := q.Get("from"); v != "" {
		f, err := time.Parse(time.DateOnly, v)
		if err != nil {
			return to, to, fmt.Errorf("bad from")
		}
		from = f
	}
	if from.After(to) {
		return to, to, fmt.Errorf("from is after to")
	}
	// каждый новый период это новый объект в S3, поэтому длину ограничиваем
	if to.Sub(from) > 366*24*time.Hour {
		return to, to, fmt.Errorf("period is longer than a year")
	}
	return from, to, nil
}

func (s *server) processedUntil() (time.Time, error) {
	out, err := s.ch("SELECT max(processed_until) FROM reports.etl_progress FINAL WHERE mart = 'user_prosthesis_daily'", nil)
	if err != nil {
		return time.Time{}, err
	}
	t, _ := time.Parse(time.DateOnly, strings.TrimSpace(string(out)))
	if t.Year() <= 1970 {
		return time.Time{}, nil
	}
	return t, nil
}

func (s *server) query(rep *report, from, to time.Time) error {
	q := `SELECT any(customer_name) OVER () AS customer_name, prosthesis_id, serial_number, model, day,
	             movements, avg_response_ms, p95_response_ms, min_battery_pct, errors
	      FROM reports.user_prosthesis_daily FINAL
	      WHERE username = {u:String} AND day BETWEEN {f:Date} AND {t:Date}
	      ORDER BY day, prosthesis_id
	      FORMAT JSONEachRow`
	out, err := s.ch(q, url.Values{"param_u": {rep.Username}, "param_f": {day(from)}, "param_t": {day(to)}})
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var rr struct {
			CustomerName string `json:"customer_name"`
			row
		}
		if err := json.Unmarshal([]byte(line), &rr); err != nil {
			return err
		}
		rep.CustomerName = rr.CustomerName
		rep.Days = append(rep.Days, rr.row)
	}
	return nil
}

func (s *server) ch(query string, params url.Values) ([]byte, error) {
	if params == nil {
		params = url.Values{}
	}
	params.Set("query", query)
	resp, err := http.Post(s.clickhouse+"/?"+params.Encode(), "text/plain", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", resp.Status, body)
	}
	return body, nil
}

func day(t time.Time) string { return t.Format(time.DateOnly) }

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
