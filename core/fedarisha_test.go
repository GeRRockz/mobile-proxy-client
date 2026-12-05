package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xtls/xray-core/core"
)

// fedarishaValidSettings — settings fedarisha-outbound в тестах (формат
// reference-клиента). Ключи — плейсхолдеры, НЕ настоящие секреты.
const fedarishaValidSettings = `"storage":{"type":"s3","bucket":"B","endpoint":"https://s3.ru1.storage.beget.cloud","region":"ru1","prefix":"fedarisha/4/","sessionsDir":"sessions","accessKey":"AK-placeholder","secretKey":"SK-placeholder"},"tuning":{"idleTimeoutSec":300,"pollIntervalMs":100,"writeIntervalMs":20,"maxFileSizeBytes":2097152}`

// fedarishaTestConfig — конфиг как после makeSavedServer (tun-инбаунд) +
// fedarisha-outbound + direct: settings подставляются аргументом, чтобы
// варианты «без поля» строились заменой строки fedarishaValidSettings.
func fedarishaTestConfig(settings string) string {
	return fmt.Sprintf(`{
  "log": {"loglevel": "info"},
  "inbounds": [{"tag":"tun","port":0,"protocol":"tun","settings":{"mtu":1500,"name":"utun9"}}],
  "outbounds": [
    {"tag":"proxy","protocol":"fedarisha","settings":{%s}},
    {"tag":"direct","protocol":"freedom","settings":{}}
  ]
}`, settings)
}

// loadFedarishaInstance грузит и собирает конфиг тем же путём, что
// startXrayInternal (core.LoadConfig + core.New). Start намеренно опущен:
// старт поднимает TUN-интерфейс и ленивую S3-сессию, для валидации конфига
// они не нужны. Валидация fedarisha происходит при сборке outbound'а
// (NewClient -> buildStorage) на этапе core.New; сеть не трогается — в
// клиентском режиме Init S3-хранилища пропускает HeadBucket
// (SkipBucketCheck).
func loadFedarishaInstance(configJSON string) error {
	config, err := core.LoadConfig("json", strings.NewReader(normalizeXHTTP(configJSON)))
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	server, err := core.New(config)
	if err != nil {
		return fmt.Errorf("new instance: %w", err)
	}
	return server.Close()
}

func TestFedarishaValidConfig(t *testing.T) {
	if err := loadFedarishaInstance(fedarishaTestConfig(fedarishaValidSettings)); err != nil {
		t.Fatalf("валидный fedarisha-конфиг (tun-inbound + s3-storage): %v", err)
	}
}

func TestFedarishaUnknownStorageType(t *testing.T) {
	cfg := fedarishaTestConfig(strings.Replace(fedarishaValidSettings, `"type":"s3"`, `"type":"gcs"`, 1))
	err := loadFedarishaInstance(cfg)
	if err == nil {
		t.Fatal("неизвестный storage.type должен давать ошибку")
	}
	if !strings.Contains(err.Error(), "unsupported storage type") {
		t.Fatalf("ошибка должна упоминать тип хранилища: %v", err)
	}
}

func TestFedarishaMissingBucket(t *testing.T) {
	cfg := fedarishaTestConfig(strings.Replace(fedarishaValidSettings, `"bucket":"B",`, "", 1))
	err := loadFedarishaInstance(cfg)
	if err == nil {
		t.Fatal("отсутствие storage.bucket должно давать ошибку")
	}
	if !strings.Contains(err.Error(), "s3 bucket is empty") {
		t.Fatalf("ошибка должна упоминать bucket: %v", err)
	}
}

func TestFedarishaNoStorage(t *testing.T) {
	cfg := fedarishaTestConfig(`"tuning":{"idleTimeoutSec":300}`)
	err := loadFedarishaInstance(cfg)
	if err == nil {
		t.Fatal("отсутствие секции settings.storage должно давать ошибку")
	}
	if !strings.Contains(err.Error(), "must contain storage") {
		t.Fatalf("ошибка должна упоминать storage: %v", err)
	}
}

// fedarishaEndpointConfig — fedarisha-конфиг с заданным storage.endpoint
// (для тестов извлечения, без загрузки инстанса).
func fedarishaEndpointConfig(endpoint string) string {
	return fmt.Sprintf(`{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
  "outbounds": [
    {"tag": "proxy", "protocol": "fedarisha", "settings": {"storage": {"type": "s3", "bucket": "B", "endpoint": %q}}},
    {"tag": "direct", "protocol": "freedom"}
  ]
}`, endpoint)
}

// TestFedarishaEndpointOf: извлечение host/port/scheme из storage.endpoint
// (с портом/без, с путём, без схемы, http); fedarisha без storage/endpoint и
// конфиг без fedarisha не дают endpoint (пробник не запускается). Сеть в
// тестах не трогается — только чистая функция разбора.
func TestFedarishaEndpointOf(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		wantHost string
		wantPort int
	}{
		{"no port", "https://s3.ru1.storage.beget.cloud", "s3.ru1.storage.beget.cloud", 443},
		{"with port and path", "https://s3.example:8443/fedarisha/4/", "s3.example", 8443},
		{"with path only", "https://s3.example/bucket/prefix", "s3.example", 443},
		{"no scheme", "s3.example", "s3.example", 443},
		{"no scheme with port", "s3.example:9000", "s3.example", 9000},
		{"http", "http://minio.lan:9000", "minio.lan", 9000},
		{"http default port", "http://minio.lan", "minio.lan", 80},
	}
	for _, tc := range cases {
		cfg := mustParse(t, fedarishaEndpointConfig(tc.endpoint))
		ep, ok := fedarishaEndpointOf(cfg)
		if !ok {
			t.Fatalf("%s: endpoint not extracted from %q", tc.name, tc.endpoint)
		}
		if ep.host != tc.wantHost || ep.port != tc.wantPort {
			t.Fatalf("%s: got host=%q port=%d, want host=%q port=%d", tc.name, ep.host, ep.port, tc.wantHost, tc.wantPort)
		}
	}

	// scheme: https по умолчанию и для endpoint без схемы.
	ep, _ := fedarishaEndpointOf(mustParse(t, fedarishaEndpointConfig("s3.example")))
	if ep.scheme != "https" {
		t.Fatalf("no-scheme endpoint must default to https, got %s", ep.scheme)
	}
	ep, _ = fedarishaEndpointOf(mustParse(t, fedarishaEndpointConfig("http://minio.lan")))
	if ep.scheme != "http" {
		t.Fatalf("http endpoint must keep scheme http, got %s", ep.scheme)
	}

	// невалидные endpoint'ы — извлечения нет
	for name, endpoint := range map[string]string{
		"empty":       "",
		"whitespace":  "   ",
		"no host":     "https://",
		"garbage url": "https://[::bad",
		"bad port":    "https://s3.example:notaport",
		"port 0":      "https://s3.example:0",
	} {
		cfg := mustParse(t, fedarishaEndpointConfig(endpoint))
		if ep, ok := fedarishaEndpointOf(cfg); ok {
			t.Fatalf("%s: unexpected success: %+v", name, ep)
		}
	}

	// fedarisha без storage / без endpoint
	noStorage := fedarishaTestConfig(`"tuning":{"idleTimeoutSec":300}`)
	if _, ok := fedarishaEndpointOf(mustParse(t, noStorage)); ok {
		t.Fatalf("fedarisha without storage must not give endpoint")
	}
	cfg := mustParse(t, fedarishaTestConfig(fedarishaValidSettings))
	cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["storage"].(map[string]any)["endpoint"] = ""
	if _, ok := fedarishaEndpointOf(cfg); ok {
		t.Fatalf("fedarisha with empty endpoint must not give endpoint")
	}

	// конфиг без fedarisha — endpoint нет, пробник не запускается
	if _, ok := fedarishaEndpointOf(mustParse(t, testConfig)); ok {
		t.Fatalf("non-fedarisha config must not give endpoint")
	}
}

// НЕ проверяются — S3-клиент создаётся со статическими кредами как есть, и
// ошибка всплывает только в рантайме при первом запросе к хранилищу.
// Swift-валидация импорта (ShareLinkParser.validateFedarishaConfig) поэтому
// строже ядра и не пропускает конфиг с пустыми ключами.
func TestFedarishaMissingCredentialsAllowed(t *testing.T) {
	cfg := fedarishaTestConfig(strings.Replace(
		fedarishaValidSettings, `,"accessKey":"AK-placeholder","secretKey":"SK-placeholder"`, "", 1))
	if err := loadFedarishaInstance(cfg); err != nil {
		t.Fatalf("форк допускает конфиг без ключей (проверка только в рантайме): %v", err)
	}
}

// Тексты ошибок валидации не должны содержать значений accessKey/secretKey.
func TestFedarishaErrorNoSecretsLeak(t *testing.T) {
	cases := map[string]string{
		"unknown type": fedarishaTestConfig(strings.Replace(fedarishaValidSettings, `"type":"s3"`, `"type":"gcs"`, 1)),
		"empty bucket": fedarishaTestConfig(strings.Replace(fedarishaValidSettings, `"bucket":"B",`, "", 1)),
		"no storage":   fedarishaTestConfig(`"tuning":{"idleTimeoutSec":300}`),
	}
	for name, cfg := range cases {
		err := loadFedarishaInstance(cfg)
		if err == nil {
			t.Fatalf("%s: ожидалась ошибка", name)
		}
		for _, secret := range []string{"AK-placeholder", "SK-placeholder"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: текст ошибки содержит значение ключа %q: %v", name, secret, err)
			}
		}
	}
}
