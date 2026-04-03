// UpdateCoords is a one-shot utility that fetches house coordinates from the
// Profitbase CRM and writes them into the local PostgreSQL properties table.
//
// Authorization flow:
//  1. SSO_REMEMBER_ME  → bearer token  (OAuth2 via sso.profitbase.ru)
//  2. bearer           → PHPSESSID     (session warm-up)
//  3. API key          → accessToken   (REST API /api/v4/json)
//  4. accessToken      → house list    (getHouses)
//  5. PHPSESSID        → coordinates   (getHouseCoords: /catalog/house/{id}/edit)
//  6. pgx              → UPDATE properties SET latitude=…, longitude=… WHERE projectname=…
//
// Required environment variables (loaded from .env next to the binary, or from the environment):
//
//	PROFITBASE_BASE_URL     — tenant base URL (e.g. https://pbXXXXX.profitbase.ru)
//	PROFITBASE_API_KEY      — Profitbase application API key
//	SSO_REMEMBER_ME_API_URL — endpoint that returns the SSO_REMEMBER_ME cookie value
//	DATABASE_URL            — PostgreSQL connection string
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ─── Constants ────────────────────────────────────────────────────────────────

const (
	ua        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/129.0.0.0 Safari/537.36"
	userAgent = "Go-Profitbase-Client/1.0"

	ssoBaseURL   = "https://sso.profitbase.ru"
	ssoAuthorize = ssoBaseURL + "/api/oauth2/authorize"
	ssoToken     = ssoBaseURL + "/api/oauth2/token"

	// oauthClientID and oauthClientSecret are public Profitbase frontend credentials,
	// not application secrets.
	oauthClientID     = "frontend_developer"
	oauthClientSecret = "frontend_developer"
	oauthRedirectURI  = "https://sso.profitbase.ru/sso-redirect"
	oauthScope        = "MAIN_USER_AUTH"

	// workerCount limits the number of concurrent requests to Profitbase.
	// Requests are additionally serialized by pbMu to protect the shared
	// HTTP session; this constant controls goroutine pool size for DB writes.
	workerCount = 4
)

// ─── Config ───────────────────────────────────────────────────────────────────

type config struct {
	apiKey           string
	ssoRememberMeURL string
	databaseURL      string
	baseURL          string
	baseURL2         string
	tenantID         string
}

func loadConfig() config {
	mustEnv := func(key string) string {
		v := os.Getenv(key)
		if v == "" {
			log.Fatalf("ENV: required variable %s is not set", key)
		}
		return v
	}

	base := mustEnv("PROFITBASE_BASE_URL")
	// Derive tenant ID from the base URL: "https://pb19356.profitbase.ru" → "pb19356"
	host := strings.TrimPrefix(base, "https://")
	tenantID := strings.Split(host, ".")[0]

	return config{
		apiKey:           mustEnv("PROFITBASE_API_KEY"),
		ssoRememberMeURL: mustEnv("SSO_REMEMBER_ME_API_URL"),
		databaseURL:      mustEnv("DATABASE_URL"),
		baseURL:          base,
		baseURL2:         base + "/api/v4/json",
		tenantID:         tenantID,
	}
}

// ─── Types ────────────────────────────────────────────────────────────────────

// StringAny unmarshals a JSON field that may be either a number or a string.
// Profitbase returns house IDs inconsistently across endpoints.
type StringAny string

func (s *StringAny) UnmarshalJSON(b []byte) error {
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*s = StringAny(n.String())
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	*s = StringAny(str)
	return nil
}

type House struct {
	ID          StringAny `json:"id"`
	ProjectID   int       `json:"projectId"`
	Title       string    `json:"title"`
	ProjectName string    `json:"projectName"`
}

type houseListResponse struct {
	Success bool    `json:"success"`
	Data    []House `json:"data"`
}

type authResponse struct {
	AccessToken string `json:"access_token"`
}

type extStoreGetResp struct {
	Ok    bool `json:"ok"`
	Found bool `json:"found"`
	Data  struct {
		Value string `json:"value"`
	} `json:"data"`
}

type ssoTokenResp struct {
	AccessToken string `json:"access_token"`
}

type houseEditResp struct {
	Success bool `json:"success"`
	Data    struct {
		Form string `json:"form"`
	} `json:"data"`
}

// ─── HTTP helpers ─────────────────────────────────────────────────────────────

func setBrowserHeaders(req *http.Request, referer string) {
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Language", "ru,en;q=0.9")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Connection", "keep-alive")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
}

func doGET(client *http.Client, u, referer string) (body, finalURL string, status int, err error) {
	req, _ := http.NewRequest("GET", u, nil)
	setBrowserHeaders(req, referer)

	resp, err := client.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()

	b, rerr := io.ReadAll(resp.Body)
	return string(b), resp.Request.URL.String(), resp.StatusCode, rerr
}

func hasCookie(jar http.CookieJar, rawURL, name string) bool {
	u, _ := url.Parse(rawURL)
	for _, c := range jar.Cookies(u) {
		if c.Name == name && c.Value != "" {
			return true
		}
	}
	return false
}

func dumpJarCookies(jar http.CookieJar, u string) string {
	uu, err := url.Parse(u)
	if err != nil {
		return ""
	}
	cc := jar.Cookies(uu)
	if len(cc) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cc))
	for _, c := range cc {
		parts = append(parts, c.Name+"="+c.Value)
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// ─── SSO / Authentication ─────────────────────────────────────────────────────

// fetchSSORememberMeFromAPI retrieves the SSO_REMEMBER_ME cookie value
// from the configured external store endpoint.
func fetchSSORememberMeFromAPI(parent context.Context, apiURL string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", ua)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET ext/store failed: %w", err)
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GET ext/store status=%d body=%s", resp.StatusCode, string(b))
	}

	var out extStoreGetResp
	if err := json.Unmarshal(b, &out); err != nil {
		return "", fmt.Errorf("decode ext/store: %w (body=%s)", err, string(b))
	}
	if !out.Ok || !out.Found {
		return "", fmt.Errorf("ext/store: ok=%v found=%v", out.Ok, out.Found)
	}
	val := strings.TrimSpace(out.Data.Value)
	if val == "" {
		return "", fmt.Errorf("ext/store returned empty value")
	}
	return val, nil
}

func seedJarWithSSORememberMe(jar http.CookieJar, rememberMe string) error {
	rememberMe = strings.TrimSpace(rememberMe)
	if rememberMe == "" {
		return fmt.Errorf("SSO_REMEMBER_ME is empty")
	}
	uSSO, _ := url.Parse("https://sso.profitbase.ru/")
	jar.SetCookies(uSSO, []*http.Cookie{{
		Name:  "SSO_REMEMBER_ME",
		Value: rememberMe,
		Path:  "/",
	}})
	return nil
}

// getAuthCodeViaSSO performs the OAuth2 authorization code redirect
// and extracts the code from the Location header.
func getAuthCodeViaSSO(ctx context.Context, jarClient *http.Client, baseURL string) (string, error) {
	state := fmt.Sprintf(`{"origin":"%s/new"}`, baseURL)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", oauthClientID)
	q.Set("redirect_uri", oauthRedirectURI)
	q.Set("scope", oauthScope)
	q.Set("state", state)

	noRedirClient := *jarClient
	noRedirClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ssoAuthorize+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := noRedirClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sso authorize: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 302 && resp.StatusCode != 303 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("sso authorize status=%d body=%s", resp.StatusCode, string(b))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("sso authorize: missing Location")
	}
	locURL, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("parse Location: %w (loc=%s)", err, loc)
	}
	code := strings.TrimSpace(locURL.Query().Get("code"))
	if code == "" {
		return "", fmt.Errorf("sso authorize: code missing in Location (loc=%s)", loc)
	}
	return code, nil
}

func exchangeAuthCodeToBearer(ctx context.Context, jarClient *http.Client, code, baseURL, tenantID string) (string, error) {
	payload := map[string]string{
		"code":          code,
		"client_id":     oauthClientID,
		"client_secret": oauthClientSecret,
		"grant_type":    "authorization_code",
		"redirect_uri":  oauthRedirectURI,
		"scope":         oauthScope,
	}
	b, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ssoToken, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("Origin", baseURL)
	req.Header.Set("Referer", baseURL+"/")

	resp, err := jarClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sso token: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("sso token status=%d body=%s", resp.StatusCode, string(body))
	}
	var out ssoTokenResp
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode sso token: %w body=%s", err, string(body))
	}
	token := strings.TrimSpace(out.AccessToken)
	if token == "" {
		return "", fmt.Errorf("sso token: empty access_token")
	}
	return token, nil
}

func fetchBearerViaSSORememberMe(ctx context.Context, jarClient *http.Client, baseURL, tenantID string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	code, err := getAuthCodeViaSSO(cctx, jarClient, baseURL)
	if err != nil {
		return "", err
	}
	return exchangeAuthCodeToBearer(cctx, jarClient, code, baseURL, tenantID)
}

// warmUpSession establishes a browser-like session on the Profitbase tenant by
// hitting /new/ and then /open-session with the bearer token.
// A successful warm-up results in a PHPSESSID cookie being set in the jar.
func warmUpSession(client *http.Client, bearer, baseURL string) error {
	if _, _, status, err := doGET(client, baseURL+"/new/", baseURL+"/new/"); err != nil {
		return fmt.Errorf("warmup GET /new/: %w", err)
	} else if status >= 400 {
		return fmt.Errorf("warmup GET /new/: status=%d", status)
	}

	req, _ := http.NewRequest("POST", baseURL+"/open-session", strings.NewReader("{}"))
	setBrowserHeaders(req, baseURL+"/new/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bearer))
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("open-session: %w", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("open-session status=%d body=%s", resp.StatusCode, string(b))
	}

	html, fin, status, err := doGET(client, baseURL+"/new/", baseURL+"/new/")
	if err != nil || status >= 400 {
		return fmt.Errorf("warmup check: status=%d fin=%s err=%v", status, fin, err)
	}
	if strings.Contains(fin, "sso.profitbase.ru") || strings.Contains(html, "sso.profitbase.ru") {
		return fmt.Errorf("session warm-up redirected back to SSO — SSO_REMEMBER_ME is invalid or expired")
	}
	return nil
}

// ensureSessionCookies runs the full SSO → bearer → PHPSESSID flow,
// retrying up to attempts times with the given delay between retries.
func ensureSessionCookies(ctx context.Context, client *http.Client, cfg config, attempts int, delay time.Duration) error {
	for i := 1; i <= attempts; i++ {
		jar, _ := cookiejar.New(nil)
		client.Jar = jar

		ssoRemember, err := fetchSSORememberMeFromAPI(ctx, cfg.ssoRememberMeURL, 20*time.Second)
		if err != nil {
			log.Printf("WARN: fetchSSORememberMeFromAPI failed (try %d/%d): %v", i, attempts, err)
			time.Sleep(delay)
			continue
		}
		ssoRemember = strings.TrimSpace(ssoRemember)
		if ssoRemember == "" {
			log.Printf("WARN: fetchSSORememberMeFromAPI returned empty value (try %d/%d)", i, attempts)
			time.Sleep(delay)
			continue
		}

		if err := seedJarWithSSORememberMe(jar, ssoRemember); err != nil {
			log.Printf("WARN: seedJar failed (try %d/%d): %v", i, attempts, err)
			time.Sleep(delay)
			continue
		}

		bearer, err := fetchBearerViaSSORememberMe(ctx, client, cfg.baseURL, cfg.tenantID)
		if err != nil {
			log.Printf("WARN: fetchBearerViaSSORememberMe failed (try %d/%d): %v", i, attempts, err)
			time.Sleep(delay)
			continue
		}

		if err := warmUpSession(client, bearer, cfg.baseURL); err != nil {
			log.Printf("WARN: warmUpSession failed (try %d/%d): %v", i, attempts, err)
			time.Sleep(delay)
			continue
		}

		if !hasCookie(client.Jar, cfg.baseURL+"/new/", "PHPSESSID") {
			_, _, _, _ = doGET(client, cfg.baseURL+"/new/", cfg.baseURL+"/new/")
		}
		if !hasCookie(client.Jar, cfg.baseURL+"/new/", "PHPSESSID") {
			log.Printf("WARN: PHPSESSID not present after warm-up (try %d/%d)", i, attempts)
			time.Sleep(delay)
			continue
		}

		log.Printf("OK: session ready (try %d/%d)", i, attempts)
		log.Printf("DEBUG cookies: %s", dumpJarCookies(client.Jar, cfg.baseURL+"/new/"))
		return nil
	}
	return fmt.Errorf("ensureSessionCookies: all %d attempts failed", attempts)
}

// ─── Profitbase REST API ──────────────────────────────────────────────────────

func authenticate(client *http.Client, cfg config) (string, error) {
	u := cfg.baseURL2 + "/authentication"
	payload, _ := json.Marshal(map[string]interface{}{
		"type": "api-app",
		"credentials": map[string]string{
			"pb_api_key": cfg.apiKey,
		},
	})
	req, _ := http.NewRequest(http.MethodPost, u, bytes.NewBuffer(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("authenticate: %w", err)
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("authenticate status=%d body=%s", resp.StatusCode, string(b))
	}
	var ar authResponse
	if err := json.Unmarshal(b, &ar); err != nil {
		return "", fmt.Errorf("decode auth: %w", err)
	}
	if strings.TrimSpace(ar.AccessToken) == "" {
		return "", fmt.Errorf("empty access_token")
	}
	return ar.AccessToken, nil
}

func getHouses(client *http.Client, accessToken, baseURL2 string) ([]House, error) {
	u := fmt.Sprintf("%s/house?access_token=%s", baseURL2, accessToken)
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getHouses: %w", err)
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getHouses status=%d body=%s", resp.StatusCode, string(b))
	}
	var hr houseListResponse
	if err := json.Unmarshal(b, &hr); err != nil {
		return nil, fmt.Errorf("decode houses: %w", err)
	}
	if !hr.Success {
		return nil, fmt.Errorf("getHouses: success=false")
	}
	return hr.Data, nil
}

type Project struct {
	ID       int    `json:"id"`
	Title    string `json:"title"`
	Location *struct {
		Latitude  *string `json:"latitude"`
		Longitude *string `json:"longitude"`
	} `json:"location"`
}

func getProjects(client *http.Client, accessToken, baseURL2 string) ([]Project, error) {
	u := fmt.Sprintf("%s/projects?access_token=%s", baseURL2, accessToken)
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getProjects: %w", err)
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getProjects status=%d body=%s", resp.StatusCode, string(b))
	}
	var pr []Project
	if err := json.Unmarshal(b, &pr); err != nil {
		return nil, fmt.Errorf("decode projects: %w", err)
	}
	return pr, nil
}

// getHouseCoords fetches the house edit form via an authenticated AJAX request
// and extracts the js-latitude / js-longitude input values.
// Requires a valid PHPSESSID in the client jar.
func getHouseCoords(client *http.Client, houseID int, baseURL string) (lat, lon string, err error) {
	u := fmt.Sprintf("%s/catalog/house/%d/edit", baseURL, houseID)

	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Referer", fmt.Sprintf("%s/catalog/house/%d", baseURL, houseID))

	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("getHouseCoords house=%d: %w", houseID, err)
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("getHouseCoords house=%d: status=%d", houseID, resp.StatusCode)
	}
	var parsed houseEditResp
	if err := json.Unmarshal(b, &parsed); err != nil {
		return "", "", fmt.Errorf("getHouseCoords house=%d: decode: %w", houseID, err)
	}
	lat = extractInputValue(parsed.Data.Form, "js-latitude")
	lon = extractInputValue(parsed.Data.Form, "js-longitude")
	if lat == "" || lon == "" {
		return "", "", fmt.Errorf("getHouseCoords house=%d: coordinates not found in form HTML", houseID)
	}
	return lat, lon, nil
}

// extractInputValue finds the value attribute of the first input element
// that has the given CSS class in the raw HTML string.
func extractInputValue(html, class string) string {
	marker := `class="` + class + `" value="`
	idx := strings.Index(html, marker)
	if idx < 0 {
		return ""
	}
	rest := html[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// ─── PostgreSQL ───────────────────────────────────────────────────────────────

func connectDB(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("pgxpool.New: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("db ping: %w", err)
	}
	return pool, nil
}

type updateStatus int

const (
	statusUpdated  updateStatus = iota
	statusNoChange              // row exists and coordinates already match
	statusNotFound              // no row with this projectname in properties
)

// updateCoords writes lat/lon into the properties table for the given projectName.
// It skips the UPDATE if the stored values already match (IS DISTINCT FROM check).
func updateCoords(ctx context.Context, pool *pgxpool.Pool, projectName string, lat, lon float64) (updateStatus, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE properties
		SET latitude = $2, longitude = $3
		WHERE projectname = $1
		  AND (latitude IS DISTINCT FROM $2 OR longitude IS DISTINCT FROM $3)
	`, projectName, lat, lon)
	if err != nil {
		return statusNotFound, err
	}
	if tag.RowsAffected() > 0 {
		return statusUpdated, nil
	}

	// RowsAffected == 0: either the row is missing or the values already match.
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM properties WHERE projectname = $1)`,
		projectName,
	).Scan(&exists); err != nil {
		return statusNotFound, fmt.Errorf("exists check: %w", err)
	}
	if !exists {
		return statusNotFound, nil
	}
	return statusNoChange, nil
}

// ─── main ─────────────────────────────────────────────────────────────────────

func main() {
	// Load .env file if present next to the binary.
	// Values already set in the environment take precedence (os.Setenv is no-op if
	// the variable is already set only when using LookupEnv, but here we overwrite;
	// place real secrets in the environment rather than .env in production).
	if data, err := os.ReadFile(".env"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok {
				v = strings.TrimSpace(v)
				v = strings.Trim(v, `"'`)
				os.Setenv(strings.TrimSpace(k), v)
			}
		}
	}

	cfg := loadConfig()
	start := time.Now()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	ctx := context.Background()

	// 1. Database connection
	pool, err := connectDB(ctx, cfg.databaseURL)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()
	log.Printf("db: connected")

	// 2. HTTP client with cookie jar
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Timeout: 60 * time.Second,
		Jar:     jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			return nil
		},
	}

	// 3. Establish authenticated session (SSO_REMEMBER_ME → bearer → PHPSESSID)
	log.Printf("auth: acquiring session cookies...")
	if err := ensureSessionCookies(ctx, client, cfg, 5, 3*time.Second); err != nil {
		log.Fatalf("ensureSessionCookies: %v", err)
	}

	// 4. REST API access token + house list
	log.Printf("auth: acquiring API access token...")
	accessToken, err := authenticate(client, cfg)
	if err != nil {
		log.Fatalf("authenticate: %v", err)
	}

	log.Printf("loading house list...")
	houses, err := getHouses(client, accessToken, cfg.baseURL2)
	if err != nil {
		log.Fatalf("getHouses: %v", err)
	}
	log.Printf("houses found: %d", len(houses))

	// 4b. Project-level coordinates as a fallback for houses with no own coordinates.
	projects, err := getProjects(client, accessToken, cfg.baseURL2)
	if err != nil {
		log.Printf("WARN: getProjects failed (project-level fallback unavailable): %v", err)
	}

	// complexCoords: ProjectName → [lat, lon] strings
	complexCoords := make(map[string][2]string)
	for _, p := range projects {
		if p.Location == nil || p.Location.Latitude == nil || p.Location.Longitude == nil {
			continue
		}
		lat := strings.TrimSpace(*p.Location.Latitude)
		lon := strings.TrimSpace(*p.Location.Longitude)
		if lat == "" || lon == "" {
			continue
		}
		complexCoords[p.Title] = [2]string{lat, lon}
	}

	// complexHouseCount: ProjectName → number of houses in that project
	complexHouseCount := make(map[string]int)
	for _, h := range houses {
		complexHouseCount[h.ProjectName]++
	}

	log.Printf("projects with coordinates: %d", len(complexCoords))

	// 5. Parallel house processing
	type result struct {
		house  House
		lat    string
		lon    string
		err    error
		status updateStatus
	}

	jobs := make(chan House, len(houses))
	results := make(chan result, len(houses))

	for _, h := range houses {
		jobs <- h
	}
	close(jobs)

	var (
		wg         sync.WaitGroup
		countOK    atomic.Int64
		countSkip  atomic.Int64
		countErrPB atomic.Int64
		countErrDB atomic.Int64
	)

	// pbMu serializes all requests to Profitbase to avoid triggering rate limits
	// or session invalidation. The goroutine pool (workerCount) therefore provides
	// concurrency only for database writes, not for Profitbase HTTP calls.
	var pbMu sync.Mutex

	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range jobs {
				r := result{house: h}

				houseIDInt, err := strconv.Atoi(string(h.ID))
				if err != nil {
					r.err = fmt.Errorf("house_id=%s is not an integer: %w", h.ID, err)
					results <- r
					continue
				}

				pbMu.Lock()
				lat, lon, err := getHouseCoords(client, houseIDInt, cfg.baseURL)
				pbMu.Unlock()

				if err != nil {
					// Fallback: if the house has no own coordinates but it is the
					// only house in its project, use the project-level coordinates.
					if strings.Contains(err.Error(), "coordinates not found") &&
						complexHouseCount[h.ProjectName] == 1 {
						if coords, ok := complexCoords[h.ProjectName]; ok {
							lat = coords[0]
							lon = coords[1]
							log.Printf("FALLBACK   house_id=%-8s title=%-40s complex=%-30s — using project coordinates",
								h.ID, h.Title, h.ProjectName)
						} else {
							r.err = fmt.Errorf("getHouseCoords: %w", err)
							results <- r
							continue
						}
					} else {
						r.err = fmt.Errorf("getHouseCoords: %w", err)
						results <- r
						continue
					}
				}
				r.lat = lat
				r.lon = lon

				if strings.TrimSpace(lat) == "" || strings.TrimSpace(lon) == "" {
					log.Printf("WARN       house_id=%-8s title=%-40s lat=%q lon=%q — empty coordinates, skipping",
						h.ID, h.Title, lat, lon)
					results <- r
					continue
				}

				latF, err := strconv.ParseFloat(lat, 64)
				if err != nil {
					r.err = fmt.Errorf("parse lat=%q: %w", lat, err)
					results <- r
					continue
				}
				lonF, err := strconv.ParseFloat(lon, 64)
				if err != nil {
					r.err = fmt.Errorf("parse lon=%q: %w", lon, err)
					results <- r
					continue
				}

				st, err := updateCoords(ctx, pool, h.Title, latF, lonF)
				if err != nil {
					r.err = fmt.Errorf("updateCoords: %w", err)
					results <- r
					continue
				}
				r.status = st
				results <- r
			}
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	for r := range results {
		h := r.house
		if r.err != nil {
			errStr := r.err.Error()
			if strings.Contains(errStr, "updateCoords") || strings.Contains(errStr, "exists check") {
				countErrDB.Add(1)
				log.Printf("ERR  [DB]   house_id=%-8s title=%-40s complex=%-30s err=%v",
					h.ID, h.Title, h.ProjectName, r.err)
			} else {
				countErrPB.Add(1)
				log.Printf("ERR  [PB]   house_id=%-8s title=%-40s complex=%-30s err=%v",
					h.ID, h.Title, h.ProjectName, r.err)
			}
			continue
		}

		switch r.status {
		case statusUpdated:
			countOK.Add(1)
			log.Printf("UPD        house_id=%-8s title=%-40s complex=%-30s lat=%s lon=%s",
				h.ID, h.Title, h.ProjectName, r.lat, r.lon)
		case statusNoChange:
			countSkip.Add(1)
			log.Printf("SKIP       house_id=%-8s title=%-40s complex=%-30s (coordinates unchanged)",
				h.ID, h.Title, h.ProjectName)
		case statusNotFound:
			countErrDB.Add(1)
			log.Printf("NOTFOUND   house_id=%-8s title=%-40s complex=%-30s (no matching row in properties)",
				h.ID, h.Title, h.ProjectName)
		}
	}

	log.Printf("─────────────────────────────────────────────────────────")
	log.Printf("total houses:       %d", len(houses))
	log.Printf("updated:            %d", countOK.Load())
	log.Printf("unchanged:          %d", countSkip.Load())
	log.Printf("profitbase errors:  %d", countErrPB.Load())
	log.Printf("database errors:    %d", countErrDB.Load())
	log.Printf("elapsed:            %v", time.Since(start))

	fmt.Print("\nPress Enter to exit...")
	fmt.Scanln()
}
