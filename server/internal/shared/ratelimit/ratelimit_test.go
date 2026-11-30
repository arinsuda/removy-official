package ratelimit

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func ipKey(c fiber.Ctx) string { return "ip:" + c.Get("X-Test-IP") }

func newApp(keyFn func(fiber.Ctx) string, max int) *fiber.App {
	app := fiber.New()
	app.Post("/", New(max, time.Hour, keyFn), func(c fiber.Ctx) error { return c.SendString("ok") })
	return app
}

func post(t *testing.T, app *fiber.App, ip, body string) *fiberResp {
	t.Helper()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-IP", ip)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	return &fiberResp{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After"), body: string(b)}
}

type fiberResp struct {
	status     int
	retryAfter string
	body       string
}

func TestLimitExceededReturns429(t *testing.T) {
	app := newApp(ipKey, 3)
	for i := 0; i < 3; i++ {
		if r := post(t, app, "1.1.1.1", "{}"); r.status != 200 {
			t.Fatalf("request %d: %d", i+1, r.status)
		}
	}
	r := post(t, app, "1.1.1.1", "{}")
	if r.status != 429 {
		t.Fatalf("want 429, got %d", r.status)
	}
	if r.retryAfter == "" {
		t.Fatal("missing Retry-After")
	}
	if !strings.Contains(r.body, `"code":"RATE_LIMITED"`) || !strings.Contains(r.body, `"error":"too many requests"`) {
		t.Fatalf("body: %s", r.body)
	}
	if other := post(t, app, "2.2.2.2", "{}"); other.status != 200 {
		t.Fatalf("other IP blocked: %d", other.status)
	}
}

func TestBodyFieldKeyHashesAndNormalizes(t *testing.T) {
	var keys []string
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		keys = append(keys, BodyKey(emailExtract)(c))
		return nil
	})
	for _, body := range []string{`{"email":"User@Example.com"}`, `{"email":"  user@example.com "}`, `{}`} {
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		if _, err := app.Test(req); err != nil {
			t.Fatal(err)
		}
	}
	if keys[0] != keys[1] {
		t.Fatalf("not normalized: %q vs %q", keys[0], keys[1])
	}
	if strings.Contains(strings.ToLower(keys[0]), "example") || strings.Contains(keys[0], "@") {
		t.Fatalf("raw email in key: %q", keys[0])
	}
	if keys[0] != "id:"+HashKey("user@example.com") || len(HashKey("x")) != 64 {
		t.Fatalf("unexpected key %q", keys[0])
	}
	if keys[2] != "" {
		t.Fatalf("missing field should give empty key, got %q", keys[2])
	}
}

func TestEmptyKeySkipsLimit(t *testing.T) {
	app := newApp(BodyKey(emailExtract), 1)
	for i := 0; i < 3; i++ {
		if r := post(t, app, "1.1.1.1", "{}"); r.status != 200 {
			t.Fatalf("unkeyed request limited: %d", r.status)
		}
	}
	for i, want := range []int{200, 429} {
		if r := post(t, app, "1.1.1.1", `{"email":"a@b.co"}`); r.status != want {
			t.Fatalf("keyed request %d: got %d want %d", i, r.status, want)
		}
	}
}

func emailExtract(b []byte) string {
	var req struct {
		Email string `json:"email"`
	}
	_ = json.Unmarshal(b, &req)
	return req.Email
}

func TestBodyKeyMatchesDTOBinding(t *testing.T) {
	app := newApp(BodyKey(emailExtract), 1)
	if r := post(t, app, "1.1.1.1", `{"email":"victim@x.co"}`); r.status != 200 {
		t.Fatalf("first: %d", r.status)
	}
	for _, body := range []string{
		`{"email":"decoy","EMAIL":"victim@x.co"}`,
		`{"EMAIL":"victim@x.co"}`,
		`{"Email":"victim@x.co"}`,
	} {
		if r := post(t, app, "1.1.1.1", body); r.status != 429 {
			t.Fatalf("bypass with %s: got %d", body, r.status)
		}
	}
}

func TestFailedOnlyIgnoresSuccesses(t *testing.T) {
	app := fiber.New()
	app.Post("/", NewFailedOnly(2, time.Hour, ipKey), func(c fiber.Ctx) error {
		if c.Get("X-Fail") == "1" {
			return c.SendStatus(401)
		}
		return c.SendString("ok")
	})
	do := func(fail string) int {
		req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
		req.Header.Set("X-Test-IP", "1.1.1.1")
		req.Header.Set("X-Fail", fail)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	for i := 0; i < 5; i++ {
		if got := do("0"); got != 200 {
			t.Fatalf("success %d limited: %d", i, got)
		}
	}
	for i, want := range []int{401, 401, 429} {
		if got := do("1"); got != want {
			t.Fatalf("failure %d: got %d want %d", i, got, want)
		}
	}
}

func TestCredentialFailuresOnlyCountsOnly401(t *testing.T) {
	app := fiber.New()
	app.Post("/", NewCredentialFailuresOnly(2, time.Hour, ipKey), func(c fiber.Ctx) error {
		switch c.Get("X-Mode") {
		case "ok":
			return c.SendString("ok")
		case "bad-body":
			return c.SendStatus(400)
		case "unverified":
			return c.SendStatus(403)
		case "db-down":
			return c.SendStatus(500)
		case "handler-err":
			return fiber.ErrServiceUnavailable
		}
		return c.SendStatus(401)
	})
	do := func(ip, mode string) *http.Response {
		req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
		req.Header.Set("X-Test-IP", ip)
		req.Header.Set("X-Mode", mode)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for i := 0; i < 5; i++ {
		for _, m := range []string{"ok", "bad-body", "unverified", "db-down", "handler-err"} {
			do("1.1.1.1", m)
		}
	}
	for i, want := range []int{401, 401, 429} {
		resp := do("1.1.1.1", "wrong")
		if resp.StatusCode != want {
			t.Fatalf("failure %d: got %d want %d (only 401s may count)", i, resp.StatusCode, want)
		}
		if want == 429 && resp.Header.Get("Retry-After") == "" {
			t.Fatal("429 must carry Retry-After")
		}
	}
	if got := do("2.2.2.2", "wrong").StatusCode; got != 401 {
		t.Fatalf("other key must be unaffected, got %d", got)
	}
}
