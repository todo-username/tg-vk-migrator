// create_session авторизует пользовательский аккаунт Telegram и сохраняет MTProto-сессию в файл.
// Аккаунт должен состоять в переносимых каналах и иметь доступ к их обсуждениям.
//
// Способы входа:
//   - QR-код (рекомендуется): сканируется в приложении Telegram, где аккаунт уже открыт;
//     SMS и коды не нужны.
//   - Код по номеру телефона: Telegram обычно присылает код НЕ по SMS, а сообщением
//     в приложение Telegram на другом устройстве.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/joho/godotenv"
	"rsc.io/qr"
)

var stdin = bufio.NewReader(os.Stdin)

func prompt(text string) string {
	fmt.Print(text)
	value, _ := stdin.ReadString('\n')
	return strings.TrimSpace(value)
}

func main() {
	_ = godotenv.Load()

	apiID, _ := strconv.Atoi(os.Getenv("TELEGRAM_API_ID"))
	apiHash := os.Getenv("TELEGRAM_API_HASH")
	if apiID == 0 || apiHash == "" {
		fmt.Fprintln(os.Stderr, "TELEGRAM_API_ID and TELEGRAM_API_HASH must be set")
		os.Exit(1)
	}
	sessionFile := os.Getenv("TELEGRAM_SESSION_FILE")
	if sessionFile == "" {
		sessionFile = "session/session.json"
	}

	if info, err := os.Stat(sessionFile); err == nil && info.IsDir() {
		fmt.Fprintf(os.Stderr, "%s является директорией (её мог создать docker). Удалите её: sudo rm -rf %s\n", sessionFile, sessionFile)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(sessionFile), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "Не удалось создать директорию для сессии: %v\n", err)
		os.Exit(1)
	}

	// Диспетчер обновлений нужен для QR-входа: Telegram присылает updateLoginToken,
	// когда QR-код отсканирован.
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)

	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: sessionFile},
		UpdateHandler:  dispatcher,
	})

	ctx := context.Background()
	if err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("failed to get auth status: %w", err)
		}
		if status.Authorized {
			fmt.Println("Уже авторизован")
			return nil
		}

		fmt.Println("Способ входа:")
		fmt.Println("  1 — QR-код (рекомендуется, SMS не нужна)")
		fmt.Println("  2 — код по номеру телефона")
		switch prompt("Выберите [1]: ") {
		case "2":
			err = loginByCode(ctx, client)
		default:
			err = loginByQR(ctx, client, loggedIn, filepath.Join(filepath.Dir(sessionFile), "login_qr.png"))
		}
		if err != nil {
			return err
		}

		self, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("failed to get current user: %w", err)
		}
		fmt.Printf("Вход выполнен: %s %s (@%s)\n", self.FirstName, self.LastName, self.Username)
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка авторизации: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Сессия успешно сохранена в %s\n", sessionFile)
}

// loginByQR показывает QR-код и ждёт, пока его отсканируют в приложении Telegram.
func loginByQR(ctx context.Context, client *telegram.Client, loggedIn qrlogin.LoggedIn, pngPath string) error {
	show := func(_ context.Context, token qrlogin.Token) error {
		code, err := qr.Encode(token.URL(), qr.M)
		if err != nil {
			return fmt.Errorf("failed to encode QR: %w", err)
		}

		fmt.Println()
		fmt.Println("Откройте Telegram на телефоне, где аккаунт уже авторизован:")
		fmt.Println("  Настройки → Устройства → Подключить устройство — и отсканируйте код.")
		fmt.Println()
		printQR(code)
		fmt.Println()

		if err := savePNG(token, pngPath); err == nil {
			fmt.Printf("Если код в терминале не читается, откройте картинку: %s\n", pngPath)
		}
		fmt.Printf("Код действует до %s, затем будет показан новый.\n", token.Expires().Local().Format("15:04:05"))
		return nil
	}

	_, err := client.QR().Auth(ctx, loggedIn, show)
	if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") || errors.Is(err, auth.ErrPasswordAuthNeeded) {
		return askPassword(ctx, client)
	}
	if err != nil {
		return fmt.Errorf("QR login failed: %w", err)
	}
	_ = os.Remove(pngPath)
	return nil
}

// printQR выводит QR-код полублоками: один символ — два модуля по вертикали.
// Рассчитано на тёмный фон терминала (светлые модули рисуются заливкой).
func printQR(code *qr.Code) {
	const quiet = 2
	size := code.Size
	light := func(x, y int) bool {
		if x < 0 || y < 0 || x >= size || y >= size {
			return true // поле вокруг кода — светлое
		}
		return !code.Black(x, y)
	}

	var b strings.Builder
	for y := -quiet; y < size+quiet; y += 2 {
		for x := -quiet; x < size+quiet; x++ {
			top, bottom := light(x, y), light(x, y+1)
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\n")
	}
	fmt.Print(b.String())
}

func savePNG(token qrlogin.Token, path string) error {
	img, err := token.Image(qr.M)
	if err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

// loginByCode — вход по коду с выводом того, куда Telegram отправил код, и возможностью переотправки.
func loginByCode(ctx context.Context, client *telegram.Client) error {
	authClient := client.Auth()

	phone := prompt("Введите номер телефона в формате +79991234567: ")

	sent, err := authClient.SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		return fmt.Errorf("failed to send code: %w", err)
	}

	for {
		var sentCode *tg.AuthSentCode
		switch s := sent.(type) {
		case *tg.AuthSentCode:
			sentCode = s
		case *tg.AuthSentCodeSuccess:
			return nil // Telegram авторизовал без кода
		default:
			return fmt.Errorf("unexpected sent code type: %T", sent)
		}

		describeSentCode(sentCode)

		code := prompt("Введите код (или r — отправить код другим способом): ")
		if code != "" && !strings.EqualFold(code, "r") {
			return signIn(ctx, client, phone, code, sentCode.PhoneCodeHash)
		}
		if _, ok := sentCode.GetNextType(); !ok {
			fmt.Println("Telegram не предлагает другого способа доставки кода. Попробуйте вход по QR-коду.")
			continue
		}
		sent, err = client.API().AuthResendCode(ctx, &tg.AuthResendCodeRequest{
			PhoneNumber:   phone,
			PhoneCodeHash: sentCode.PhoneCodeHash,
		})
		if err != nil {
			return fmt.Errorf("failed to resend code: %w", err)
		}
	}
}

func signIn(ctx context.Context, client *telegram.Client, phone, code, phoneCodeHash string) error {
	_, err := client.Auth().SignIn(ctx, phone, code, phoneCodeHash)
	if errors.Is(err, auth.ErrPasswordAuthNeeded) {
		return askPassword(ctx, client)
	}
	if err != nil {
		return fmt.Errorf("failed to sign in: %w", err)
	}
	return nil
}

func askPassword(ctx context.Context, client *telegram.Client) error {
	password := prompt("Введите облачный пароль (2FA): ")
	if _, err := client.Auth().Password(ctx, password); err != nil {
		return fmt.Errorf("failed to sign in with password: %w", err)
	}
	return nil
}

func describeSentCode(s *tg.AuthSentCode) {
	switch t := s.Type.(type) {
	case *tg.AuthSentCodeTypeApp:
		fmt.Println("Код отправлен СООБЩЕНИЕМ В ПРИЛОЖЕНИЕ Telegram (чат «Telegram» с синей галочкой)")
		fmt.Println("на другом устройстве, где вы уже вошли. По SMS он не придёт.")
	case *tg.AuthSentCodeTypeSMS:
		fmt.Println("Код отправлен по SMS.")
	case *tg.AuthSentCodeTypeCall:
		fmt.Println("Код будет продиктован звонком.")
	case *tg.AuthSentCodeTypeFlashCall:
		fmt.Println("Telegram позвонит; код — последние цифры номера звонящего.")
	case *tg.AuthSentCodeTypeMissedCall:
		fmt.Printf("Telegram позвонит; код — последние %d цифр номера (начинается с %s).\n", t.Length, t.Prefix)
	case *tg.AuthSentCodeTypeFragmentSMS:
		fmt.Printf("Код отправлен через Fragment: %s\n", t.URL)
	case *tg.AuthSentCodeTypeEmailCode:
		fmt.Printf("Код отправлен на почту %s\n", t.EmailPattern)
	case *tg.AuthSentCodeTypeSetUpEmailRequired:
		fmt.Println("Telegram требует привязать e-mail для входа из этого приложения — так эта утилита не умеет.")
		fmt.Println("Используйте вход по QR-коду.")
	case *tg.AuthSentCodeTypeFirebaseSMS, *tg.AuthSentCodeTypeSMSWord, *tg.AuthSentCodeTypeSMSPhrase:
		fmt.Printf("Код отправлен по SMS (%T).\n", t)
	default:
		fmt.Printf("Код отправлен способом %T.\n", t)
	}

	if next, ok := s.GetNextType(); ok {
		timeout := ""
		if sec, ok := s.GetTimeout(); ok {
			timeout = fmt.Sprintf(" (через %d с)", sec)
		}
		fmt.Printf("Запасной способ%s: %T — введите r, чтобы его запросить.\n", timeout, next)
	}
}
