package global

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// 连接串里的每个值都必须原样到达驱动：空密码、带空格/引号/反斜杠的密码都不能
// 让后面的参数错位。用 pgx 自己的解析器校验。
func TestPgConfigDSNRoundTrip(t *testing.T) {
	passwords := []string{"", "plain", "with space", `quo'te`, `back\slash`, `mix ' \ = end`}
	for _, password := range passwords {
		cfg := pgConfigStruct{Host: "db.example", Port: "5433", User: "tide user", Password: password, DBName: "tide_gauge"}
		parsed, err := pgx.ParseConfig(cfg.DSN(""))
		if err != nil {
			t.Fatalf("password %q: ParseConfig error: %v", password, err)
		}
		if parsed.Host != "db.example" || parsed.Port != 5433 || parsed.User != "tide user" ||
			parsed.Password != password || parsed.Database != "tide_gauge" {
			t.Fatalf("password %q: parsed host=%q port=%d user=%q password=%q database=%q",
				password, parsed.Host, parsed.Port, parsed.User, parsed.Password, parsed.Database)
		}
	}

	parsed, err := pgx.ParseConfig(pgConfigStruct{Host: "h", Port: "5432", User: "u", DBName: "configured"}.DSN("override"))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Database != "override" {
		t.Fatalf("database = %q, want the explicit override", parsed.Database)
	}
}

func TestJwtConfigUnmarshalAndTemplate(t *testing.T) {
	orig := Config
	t.Cleanup(func() { Config = orig })

	b, err := os.ReadFile("../config.template.json")
	if err != nil {
		t.Fatalf("read config.template.json: %v", err)
	}
	Config.Jwt.Secret = "stale"
	Config.Jwt.Expire = 0
	if err := json.Unmarshal(b, &Config); err != nil {
		t.Fatalf("unmarshal config.template.json: %v", err)
	}
	if Config.Jwt.Expire != 21600 {
		t.Fatalf("template jwt.expire = %d, want 21600", Config.Jwt.Expire)
	}
	if Config.Jwt.Secret != "" {
		t.Fatalf("template jwt.secret must be empty, got %q", Config.Jwt.Secret)
	}

	raw := []byte(`{"jwt":{"secret":"0123456789abcdef0123456789abcdef","expire":7200}}`)
	if err := json.Unmarshal(raw, &Config); err != nil {
		t.Fatalf("unmarshal jwt config: %v", err)
	}
	if Config.Jwt.Secret != "0123456789abcdef0123456789abcdef" || Config.Jwt.Expire != 7200 {
		t.Fatalf("unexpected jwt config: secret=%q expire=%d", Config.Jwt.Secret, Config.Jwt.Expire)
	}
}
