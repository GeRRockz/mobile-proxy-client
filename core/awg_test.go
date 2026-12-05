package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

// awgTestLink собирает синтетическую vpn://-ссылку Amnezia по реальному
// формату: base64url(qCompress(JSON)), qCompress = 4 байта big-endian длины
// распакованных данных + zlib-поток. Ключи — фейковые 32-байтные (не секреты).
func awgTestLink(t *testing.T) string {
	t.Helper()

	// детерминированные фейковые 32 байта → base64-ключ (не секрет)
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	fakeKey := base64.StdEncoding.EncodeToString(raw)
	lastConfig := map[string]any{
		"client_priv_key":       fakeKey,
		"client_pub_key":        fakeKey,
		"psk_key":               fakeKey,
		"server_pub_key":        fakeKey,
		"hostName":              "awg.example.com",
		"port":                  51820,
		"client_ip":             "10.8.1.2",
		"allowed_ips":           []string{"0.0.0.0/0", "::/0"},
		"mtu":                   "1376",
		"persistent_keep_alive": "25-35",
		// last_config дублирует obfuscation (пустые значения — добираем из контейнера)
		"Jc":             "",
		"RandomTrailers": "",
	}
	lastConfigJSON, err := json.Marshal(lastConfig)
	if err != nil {
		t.Fatalf("marshal last_config: %v", err)
	}

	link := map[string]any{
		"containers": []any{
			map[string]any{
				"container": "amnezia-awg2",
				"awg": map[string]any{
					"Jc":                   "4",
					"Jmin":                 "10",
					"Jmax":                 "50",
					"S1":                   "12",
					"S2":                   "12",
					"S3":                   "12",
					"S4":                   "12",
					"H1":                   "1234567",
					"H2":                   "2234567",
					"H3":                   "3234567",
					"H4":                   "4234567",
					"I1":                   "",
					"I2":                   "",
					"I3":                   "",
					"I4":                   "",
					"I5":                   "",
					"RandomTrailers":       "on",
					"DisableCookies":       "on",
					"HeaderProtectionKey":  base64.StdEncoding.EncodeToString(raw),
					"KeepaliveTimeout":     "25",
					"RekeyAfterTime":       "120",
					"RekeyTimeout":         "5",
					"RejectAfterTime":      "180",
					"MaxHandshakeAttempts": "70",
					"last_config":          string(lastConfigJSON),
				},
			},
		},
		"defaultContainer": "amnezia-awg2",
		"description":      "Тестовый AWG",
		"dns1":             "1.1.1.1",
		"dns2":             "1.0.0.1",
		"hostName":         "awg.example.com",
	}
	linkJSON, err := json.Marshal(link)
	if err != nil {
		t.Fatalf("marshal link: %v", err)
	}

	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(linkJSON); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	payload := buf.Bytes()

	out := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(payload)))
	copy(out[4:], payload)
	return "vpn://" + base64.RawURLEncoding.EncodeToString(out)
}

func TestParseAwgLink(t *testing.T) {
	cfg, err := parseAwgLink(awgTestLink(t))
	if err != nil {
		t.Fatalf("parseAwgLink: %v", err)
	}

	if cfg.Description != "Тестовый AWG" {
		t.Errorf("description = %q", cfg.Description)
	}
	if cfg.DNS1 != "1.1.1.1" || cfg.DNS2 != "1.0.0.1" {
		t.Errorf("dns = %q/%q", cfg.DNS1, cfg.DNS2)
	}
	if cfg.HostName != "awg.example.com" || cfg.Port != 51820 {
		t.Errorf("endpoint = %s:%d", cfg.HostName, cfg.Port)
	}
	if cfg.ClientIP != "10.8.1.2" {
		t.Errorf("client_ip = %q", cfg.ClientIP)
	}
	if cfg.MTU != 1376 {
		t.Errorf("mtu = %d", cfg.MTU)
	}
	if cfg.PersistentKeepalive != "25-35" {
		t.Errorf("persistent_keep_alive = %q", cfg.PersistentKeepalive)
	}
	if len(cfg.AllowedIPs) != 2 || cfg.AllowedIPs[0] != "0.0.0.0/0" || cfg.AllowedIPs[1] != "::/0" {
		t.Errorf("allowed_ips = %v", cfg.AllowedIPs)
	}
	if cfg.Jc != "4" || cfg.Jmin != "10" || cfg.Jmax != "50" {
		t.Errorf("junk params = %q/%q/%q", cfg.Jc, cfg.Jmin, cfg.Jmax)
	}
	if cfg.S1 != "12" || cfg.S2 != "12" {
		t.Errorf("special params = %q/%q", cfg.S1, cfg.S2)
	}
	if cfg.S3 != "12" || cfg.S4 != "12" {
		t.Errorf("special params (3.1) = %q/%q", cfg.S3, cfg.S4)
	}
	if cfg.H1 != "1234567" || cfg.H4 != "4234567" {
		t.Errorf("headers = %q..%q", cfg.H1, cfg.H4)
	}
	if cfg.RandomTrailers != "on" || cfg.DisableCookies != "on" {
		t.Errorf("flags = %q/%q", cfg.RandomTrailers, cfg.DisableCookies)
	}

	// ключи base64 → 32 байта (через Validate уже проверено; проверим конверт)
	hex, err := awgKeyB64ToHex(cfg.ClientPrivKey)
	if err != nil {
		t.Fatalf("awgKeyB64ToHex: %v", err)
	}
	if hex != "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20" {
		t.Errorf("hex key = %s", hex)
	}
}

func TestParseAwgLinkErrors(t *testing.T) {
	// не vpn://
	if _, err := parseAwgLink("https://example.com"); err == nil {
		t.Error("non-vpn:// link accepted")
	}
	// битый base64
	if _, err := parseAwgLink("vpn://!!!not-base64!!!"); err == nil {
		t.Error("invalid base64 accepted")
	}
	// битый zlib
	if _, err := parseAwgLink("vpn://" + base64.RawURLEncoding.EncodeToString([]byte{0, 0, 0, 4, 1, 2, 3, 4})); err == nil {
		t.Error("invalid zlib accepted")
	}
	// битый JSON (валидный zlib-поток)
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write([]byte("not json"))
	_ = zw.Close()
	if _, err := parseAwgLink("vpn://" + base64.RawURLEncoding.EncodeToString(append([]byte{0, 0, 0, 8}, buf.Bytes()...))); err == nil {
		t.Error("invalid json accepted")
	}
	// нет контейнера awg
	linkJSON, _ := json.Marshal(map[string]any{
		"containers": []any{map[string]any{"container": "openvpn"}},
	})
	var buf2 bytes.Buffer
	zw2 := zlib.NewWriter(&buf2)
	_, _ = zw2.Write(linkJSON)
	_ = zw2.Close()
	if _, err := parseAwgLink("vpn://" + base64.RawURLEncoding.EncodeToString(append([]byte{0, 0, 0, byte(len(linkJSON))}, buf2.Bytes()...))); err == nil {
		t.Error("link without awg container accepted")
	}
}

// TestBuildAWGUAPI: UAPI-строка из конфига — hex-ключи, obfuscation-числа
// (AWG 3.1: s3/s4, header_protection_key, random_trailers/disable_cookies,
// тайминги), endpoint, allowed_ip по строке на префикс, диапазоны UintRange
// («25-35») — как есть.
func TestBuildAWGUAPI(t *testing.T) {
	cfg, err := parseAwgLink(awgTestLink(t))
	if err != nil {
		t.Fatalf("parseAwgLink: %v", err)
	}
	uapi := buildAWGUAPI(cfg)
	t.Logf("uapi:\n%s", uapi)

	hexKey := "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	for _, want := range []string{
		"private_key=" + hexKey,
		"replace_peers=true",
		"jc=4",
		"jmin=10",
		"jmax=50",
		"s1=12",
		"s2=12",
		"s3=12",
		"s4=12",
		"h1=1234567",
		"h4=4234567",
		"header_protection_key=" + hexKey,
		"random_trailers=true",
		"disable_cookies=true",
		"rekey_after_time=120",
		"rekey_timeout=5",
		"reject_after_time=180",
		"keepalive_timeout=25",
		"max_handshake_attempts=70",
		"public_key=" + hexKey,
		"preshared_key=" + hexKey,
		"endpoint=awg.example.com:51820",
		"replace_allowed_ips=true",
		"allowed_ip=0.0.0.0/0",
		"allowed_ip=::/0",
	} {
		if !strings.Contains(uapi, want+"\n") {
			t.Errorf("uapi missing %q", want)
		}
	}
	// persistent_keepalive: диапазон «25-35» — как есть (UintRange в v3)
	if !strings.Contains(uapi, "persistent_keepalive_interval=25-35\n") {
		t.Error("uapi missing persistent_keepalive_interval=25-35")
	}
	// пустые obfuscation (I1..I5 в фикстуре пустые) не эмитятся
	for _, absent := range []string{"i1=", "i2=", "i3=", "i4=", "i5="} {
		if strings.Contains(uapi, absent) {
			t.Errorf("uapi contains empty key %q", absent)
		}
	}

	// порядок: device-секция до первой public_key (peer-секция начинается с неё)
	if idx := strings.Index(uapi, "public_key="); idx < 0 || !strings.Contains(uapi[:idx], "private_key=") {
		t.Error("device section must precede peer public_key")
	}
}

// TestPingOneAWGWrapperErrors: обёртка {"awg":{...}} с битой ссылкой —
// ошибка пинга с префиксом протокола; с двумя секциями — ошибка обёртки.
func TestPingOneAWGWrapperErrors(t *testing.T) {
	_, err := pingOne(`{"awg":{"url":"vpn://bad"},"remarks":"x"}`, "http://127.0.0.1:1/")
	if err == nil || !strings.HasPrefix(err.Error(), "awg ping:") {
		t.Fatalf("pingOne awg error = %v, want awg ping prefix", err)
	}
	_, err = pingOne(`{"awg":{"url":"vpn://bad"},"naive":{"server":"x","port":443,"username":"u","password":"p"}}`, "http://127.0.0.1:1/")
	if err == nil {
		t.Fatal("two-section wrapper accepted")
	}
}

// TestParseAwgLinkZlibBomb: распаковка vpn://-ссылки ограничена —
// zlib-бомба (2 МиБ распакованных) отклоняется ошибкой, а не OOM.
func TestParseAwgLinkZlibBomb(t *testing.T) {
	linkJSON := []byte(`{"description":"` + strings.Repeat("A", 2<<20) + `"}`)
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(linkJSON); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	out := make([]byte, 4+buf.Len())
	copy(out[4:], buf.Bytes())
	link := "vpn://" + base64.RawURLEncoding.EncodeToString(out)

	if _, err := parseAwgLink(link); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("zlib bomb parse err = %v, want 'exceeds' limit", err)
	}
}
