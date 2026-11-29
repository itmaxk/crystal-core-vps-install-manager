package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// MX Keyboard Switcher — отдельный демон в X-сессии: исправляет слово,
// набранное в чужой раскладке (ghbdtn → привет), и переключает раскладку.
const (
	mxKeyboardRepo          = "itmaxk/mx-keyboard-switcher"
	mxKeyboardPath          = "/usr/local/bin/mx-keyboard-switcher"
	mxKeyboardAutostartPath = "/etc/xdg/autostart/mx-keyboard-switcher.desktop"
)

// mxKeyboardAssetName — имя linux-ассета релиза для архитектуры установщика.
func mxKeyboardAssetName(goarch string) (string, bool) {
	switch goarch {
	case "amd64":
		return "mx-keyboard-switcher-x86_64-unknown-linux-gnu.tar.gz", true
	case "arm64":
		return "mx-keyboard-switcher-aarch64-unknown-linux-gnu.tar.gz", true
	}
	return "", false
}

// parseSHA256Digest достаёт hex из «sha256:...» (GitHub Releases API).
func parseSHA256Digest(digest string) string {
	digest = strings.TrimSpace(digest)
	if !strings.HasPrefix(digest, "sha256:") {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(digest, "sha256:"))
}

// installMXKeyboard скачивает последний релиз, проверяет SHA-256 и кладёт
// бинарник в /usr/local/bin. Возвращает тег установленного релиза.
func installMXKeyboard() (string, error) {
	return installMXKeyboardTo(mxKeyboardPath)
}

func installMXKeyboardTo(dest string) (string, error) {
	assetName, ok := mxKeyboardAssetName(runtime.GOARCH)
	if !ok {
		return "", fmt.Errorf("MX Keyboard Switcher не поддерживает архитектуру %s", runtime.GOARCH)
	}
	rel, err := fetchGitHubLatestRelease(mxKeyboardRepo, 30*time.Second)
	if err != nil {
		return "", err
	}
	var asset *githubAsset
	for i := range rel.Assets {
		if rel.Assets[i].Name == assetName {
			asset = &rel.Assets[i]
			break
		}
	}
	if asset == nil {
		return "", fmt.Errorf("в релизе %s нет файла %s", rel.TagName, assetName)
	}

	url, accept := assetDownloadURL(*asset)
	resp, err := githubGet(url, accept, 10*time.Minute)
	if err != nil {
		return "", fmt.Errorf("не удалось скачать MX Keyboard Switcher: %w", err)
	}
	defer resp.Body.Close()

	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return "", err
	}
	archive, err := os.CreateTemp(filepath.Dir(dest), ".mx-keyboard-switcher-*")
	if err != nil {
		return "", fmt.Errorf("нет прав на запись в %s: %w", filepath.Dir(dest), err)
	}
	archivePath := archive.Name()
	defer os.Remove(archivePath)

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(archive, h), io.LimitReader(resp.Body, 64<<20)); err != nil {
		archive.Close()
		return "", err
	}
	if err := archive.Close(); err != nil {
		return "", err
	}

	expected := parseSHA256Digest(asset.Digest)
	if expected == "" {
		fmt.Println(warnStyle.Render("⚠ В релизе нет SHA-256 — контрольная сумма MX Keyboard Switcher не проверяется"))
	} else if got := hex.EncodeToString(h.Sum(nil)); got != expected {
		return "", fmt.Errorf("контрольная сумма не совпала (ожидалась %s, получена %s) — установка отменена", expected, got)
	}

	if err := extractMXKeyboard(archivePath, dest); err != nil {
		return "", err
	}
	return rel.TagName, nil
}

// extractMXKeyboard достаёт единственный бинарник из tar.gz и атомарно кладёт
// его на место: запущенные экземпляры продолжают работать со старого inode.
func extractMXKeyboard(archivePath, dest string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		if path.Base(hdr.Name) != "mx-keyboard-switcher" {
			continue
		}
		tmp := dest + ".new"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(tr, 64<<20)); err != nil {
			out.Close()
			os.Remove(tmp)
			return err
		}
		if err := out.Close(); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Chmod(tmp, 0755); err != nil {
			os.Remove(tmp)
			return err
		}
		return os.Rename(tmp, dest)
	}
	return fmt.Errorf("в архиве %s нет бинарника mx-keyboard-switcher", filepath.Base(archivePath))
}

// moduleMXKeyboard ставит и запускает MX Keyboard Switcher в X-сессиях.
func moduleMXKeyboard(cfg *Config) error {
	if dryRun {
		fmt.Println(dryStyle.Render("  [DRY-RUN] Скачивание последней версии MX Keyboard Switcher с GitHub Releases"))
	} else {
		tag, err := installMXKeyboard()
		if err != nil {
			return err
		}
		fmt.Println(okStyle.Render("✓ MX Keyboard Switcher " + tag))
		appendLog("MX Keyboard Switcher: установлен " + tag + "\n")
	}
	if err := writeEmbeddedFile("configs/mx-keyboard-switcher.desktop", mxKeyboardAutostartPath, 0644); err != nil {
		return err
	}
	err := runBash(*cfg, startSessionCommandFn+`
		pkill -f "$MXKS" 2>/dev/null || true
		for _ in $(seq 1 30); do
			pgrep -f "$MXKS" >/dev/null 2>&1 || break
			sleep 0.1
		done
		apt_install libx11-6 libxtst6 libxi6 libxfixes3 libdbus-1-3

		# upstream install.sh ставит автозапуск в ~/.local/bin; он перекрыл бы
		# системный и запускал старую копию. Убираем только такие записи.
		for f in /home/*/.config/autostart/mx-keyboard-switcher.desktop /root/.config/autostart/mx-keyboard-switcher.desktop; do
			if [ -f "$f" ] && grep -q '/\.local/bin/mx-keyboard-switcher' "$f"; then
				rm -f "$f"
			fi
		done

		start_in_sessions "$MXKS"
	`, "MXKS="+mxKeyboardPath)
	if err != nil {
		return err
	}
	if !dryRun && !fileContains("/etc/default/keyboard", `"us,ru"`) {
		fmt.Println(warnStyle.Render("⚠ MX Keyboard Switcher работает с RU/EN: установите модуль «Русская раскладка», иначе переключать нечего."))
	}
	return nil
}
