// vk_auth выполняет вход через VK ID (OAuth 2.1 + PKCE) и сохраняет токены в файл, откуда их берёт мигратор (и сам обновляет access token).
//
// Перед запуском создайте веб-приложение на https://id.vk.com/about/business/go,
// укажите в нём доверенный Redirect URL (по умолчанию http://localhost:8765/callback) и включите доступы wall, photos, video, docs, groups.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/joho/godotenv"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

type callback struct {
	code, state, deviceID string
	err                   error
}

func main() {
	_ = godotenv.Load()

	tokenFile := envOr("VK_TOKEN_FILE", "session/vk_token.json")
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "refresh" {
			fail("использование: vk_auth [refresh]")
		}

		refreshExisting(tokenFile)

		return
	}

	clientID := os.Getenv("VK_CLIENT_ID")
	if clientID == "" {
		fail("VK_CLIENT_ID не задан: укажите ID приложения VK ID в .env")
	}

	redirectURI := envOr("VK_REDIRECT_URI", "http://localhost:8765/callback")
	scope := envOr("VK_SCOPE", vkid.DefaultScope)

	verifier, err := vkid.RandomString(64)
	if err != nil {
		fail("не удалось сгенерировать code_verifier: %v", err)
	}

	state, err := vkid.RandomString(32)
	if err != nil {
		fail("не удалось сгенерировать state: %v", err)
	}

	authURL := vkid.BuildAuthURL(clientID, redirectURI, scope, state, vkid.CodeChallenge(verifier))

	results := make(chan callback, 2)
	srv := startCallbackServer(redirectURI, results)

	fmt.Println("1. Откройте ссылку в браузере под аккаунтом-администратором сообщества VK:")
	fmt.Println()
	fmt.Println(authURL)
	fmt.Println()
	fmt.Println("2. Разрешите доступ. После этого браузер перейдёт на", redirectURI)

	if srv != nil {
		fmt.Println("   Если мигратор запущен на этом же компьютере, ответ будет принят автоматически.")
	}

	fmt.Println("   Если страница не открылась (например, сервер удалённый) — скопируйте")
	fmt.Println("   ПОЛНЫЙ адрес из адресной строки браузера и вставьте сюда.")
	fmt.Print("\nАдрес после редиректа: ")

	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		results <- parseRedirect(line)
	}()

	res := <-results
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(shutdownCtx)
		cancel()
	}
	fmt.Println()

	if res.err != nil {
		fail("%v", res.err)
	}

	if res.state != state {
		fail("state не совпадает: ответ относится к другому запросу авторизации, запустите vk_auth заново")
	}

	if res.deviceID == "" {
		fail("в ответе VK нет device_id")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	token, err := vkid.Exchange(ctx, nil, clientID, redirectURI, res.code, verifier, res.deviceID, state)
	if err != nil {
		fail("не удалось получить токен: %v", err)
	}

	if err := vkid.SaveToken(tokenFile, token); err != nil {
		fail("не удалось сохранить токен в %s: %v", tokenFile, err)
	}

	fmt.Printf("Токен сохранён в %s\n", tokenFile)
	fmt.Printf("Пользователь VK: id%d, права: %s\n", token.UserID, token.Scope)

	missing := missingScopes(scope, token.Scope)
	if len(missing) > 0 {
		fmt.Printf("ВНИМАНИЕ: VK не выдал права: %s. Включите их в настройках приложения VK ID (раздел «Доступы»)\n", strings.Join(missing, ", "))
		fmt.Println("и запустите vk_auth ещё раз — иначе часть контента не перенесётся.")
	}

	if users, err := api.NewVK(token.AccessToken).UsersGet(nil); err == nil && len(users) > 0 {
		fmt.Printf("Проверка API: вошли как %s %s\n", users[0].FirstName, users[0].LastName)
	} else if err != nil {
		fmt.Printf("Проверка API не удалась: %v\n", err)
	}
}

func refreshExisting(tokenFile string) {
	source, err := vkid.NewTokenSource(tokenFile)
	if err != nil {
		fail("не удалось загрузить существующий файл VK ID из VK_TOKEN_FILE")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	err = source.RefreshExisting(ctx)
	cancel()
	if err != nil {
		// Ответ VK ID может содержать секреты, поэтому выводим только фиксированное сообщение.
		fail("обновление VK ID не подтверждено: проверьте доступность VK ID, исходную авторизацию и права записи файла")
	}

	fmt.Println("Токен VK ID обновлён и сохранён.")
}

func startCallbackServer(redirectURI string, results chan<- callback) *http.Server {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return nil
	}

	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" {
		return nil
	}

	port := u.Port()
	if port == "" {
		port = "80"
	}

	path := u.Path
	if path == "" {
		path = "/"
	}

	mux := http.NewServeMux()

	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		res := parseQuery(r.URL.Query())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")

		if res.err != nil {
			fmt.Fprintf(w, "<h3>Ошибка: %s</h3>", html.EscapeString(res.err.Error()))
		} else {
			fmt.Fprint(w, "<h3>Готово. Вкладку можно закрыть и вернуться в терминал.</h3>")
		}

		select {
		case results <- res:
		default:
		}
	})

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		fmt.Printf("(не удалось занять порт %s для автоматического приёма ответа: %v)\n", port, err)

		return nil
	}

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("callback server: %v\n", err)
		}
	}()

	return srv
}

func parseRedirect(raw string) callback {
	u, err := url.Parse(raw)
	if err != nil {
		return callback{err: fmt.Errorf("не удалось разобрать адрес: %w", err)}
	}

	q := u.Query()
	// На случай, если параметры пришли во фрагменте (#...).
	if q.Get("code") == "" && q.Get("error") == "" && u.Fragment != "" {
		if fq, err := url.ParseQuery(u.Fragment); err == nil {
			q = fq
		}
	}

	return parseQuery(q)
}

func parseQuery(q url.Values) callback {
	if e := q.Get("error"); e != "" {
		return callback{err: fmt.Errorf("VK вернул ошибку: %s: %s", e, q.Get("error_description"))}
	}

	code := q.Get("code")
	if code == "" {
		return callback{err: errors.New("в адресе нет параметра code")}
	}

	return callback{code: code, state: q.Get("state"), deviceID: q.Get("device_id")}
}

func missingScopes(requested, granted string) []string {
	have := make(map[string]bool)

	for _, s := range strings.Fields(strings.ReplaceAll(granted, ",", " ")) {
		have[s] = true
	}

	var missing []string
	for _, s := range strings.Fields(requested) {
		if !have[s] {
			missing = append(missing, s)
		}
	}

	return missing
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "Ошибка: "+format+"\n", args...)
	os.Exit(1)
}
