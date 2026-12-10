package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Параметры бана из configs/jail.local.tmpl — для подсказок пользователю.
const (
	f2bMaxRetry = 5
	f2bFindTime = "10 минут"
	f2bBanTime  = "1 час"
)

// jailConfig — данные для configs/jail.local.tmpl.
type jailConfig struct {
	SSHPort  string // порты sshd через запятую
	IgnoreIP string // адреса администраторов через пробел (не банятся)
}

// adminIPs возвращает адреса, с которых сейчас открыты SSH-сессии администратора:
// сессия, из которой запущена программа (SSH_CONNECTION в окружении процесса или его
// предков — sudo это окружение обычно сбрасывает), и все SSH-сессии из systemd-logind.
// Logind видит и туннели без терминала (ssh -N -L), через которые идёт RDP, а в его
// списке есть только прошедшие аутентификацию сессии, поэтому перебор паролей туда не попадёт.
func adminIPs() []string {
	var ips []string
	add := func(raw string) {
		ip := net.ParseIP(strings.Trim(strings.TrimSpace(raw), "[]"))
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			return
		}
		if s := ip.String(); !contains(ips, s) {
			ips = append(ips, s)
		}
	}

	for _, env := range ancestorSSHEnv() {
		add(sshConnectionIP(env))
	}
	for _, host := range logindSSHHosts() {
		add(host)
	}
	return ips
}

// sshConnectionIP достаёт адрес клиента из SSH_CONNECTION/SSH_CLIENT ("IP порт ...").
func sshConnectionIP(value string) string {
	f := strings.Fields(value)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// ancestorSSHEnv собирает SSH_CONNECTION/SSH_CLIENT из окружения текущего процесса и его предков.
func ancestorSSHEnv() []string {
	var out []string
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT"} {
		if v := os.Getenv(name); v != "" {
			out = append(out, v)
		}
	}
	pid := os.Getppid()
	for i := 0; i < 32 && pid > 1; i++ {
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil {
			for _, kv := range strings.Split(string(data), "\x00") {
				if v, ok := strings.CutPrefix(kv, "SSH_CONNECTION="); ok && v != "" {
					out = append(out, v)
				} else if v, ok := strings.CutPrefix(kv, "SSH_CLIENT="); ok && v != "" {
					out = append(out, v)
				}
			}
		}
		pid = parentPID(pid)
	}
	return out
}

func parentPID(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// Имя процесса в скобках может содержать пробелы: поля считаем после последней ')'.
	s := string(data)
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		s = s[i+1:]
	}
	f := strings.Fields(s)
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// logindSSHHosts возвращает RemoteHost всех активных SSH-сессий из systemd-logind.
func logindSSHHosts() []string {
	out, err := exec.Command("loginctl", "list-sessions", "--no-legend").Output()
	if err != nil {
		return nil
	}
	var hosts []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		props, err := exec.Command("loginctl", "show-session", f[0], "-p", "Service", "-p", "RemoteHost").Output()
		if err != nil {
			continue
		}
		if host, ok := parseLogindSSHSession(string(props)); ok {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// parseLogindSSHSession разбирает вывод `loginctl show-session -p Service -p RemoteHost`.
func parseLogindSSHSession(props string) (string, bool) {
	var service, host string
	for _, line := range strings.Split(props, "\n") {
		if v, ok := strings.CutPrefix(line, "Service="); ok {
			service = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "RemoteHost="); ok {
			host = strings.TrimSpace(v)
		}
	}
	return host, service == "sshd" && host != ""
}

// jailIgnoreIP — значение ignoreip для jail.local: localhost плюс адреса администраторов.
func jailIgnoreIP(ips []string) string {
	return strings.Join(append([]string{"127.0.0.1/8", "::1"}, ips...), " ")
}

type sshKeyInfo struct {
	Fingerprint string // SHA256:... — как у `ssh-keygen -lf`
	Type        string
	Comment     string
}

// sshKeyFingerprint считает отпечаток ключа из строки authorized_keys (опции перед ключом допускаются).
func sshKeyFingerprint(line string) (sshKeyInfo, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return sshKeyInfo{}, false
	}
	loc := sshKeyRe.FindStringIndex(line)
	if loc == nil {
		return sshKeyInfo{}, false
	}
	f := strings.Fields(line[loc[0]:loc[1]])
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return sshKeyInfo{}, false
	}
	sum := sha256.Sum256(blob)
	return sshKeyInfo{
		Fingerprint: "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]),
		Type:        f[0],
		Comment:     strings.TrimSpace(line[loc[1]:]),
	}, true
}

// readKeyFingerprints читает ключи из файлов authorized_keys без повторов.
func readKeyFingerprints(files ...string) []sshKeyInfo {
	var keys []sshKeyInfo
	seen := map[string]bool{}
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			if k, ok := sshKeyFingerprint(sc.Text()); ok && !seen[k.Fingerprint] {
				seen[k.Fingerprint] = true
				keys = append(keys, k)
			}
		}
		f.Close()
	}
	return keys
}

// hardeningLoginKeys возвращает пользователя, под которым можно будет войти после
// ssh_hardening, и ключи, которые у него будут (для create_user — те, что он перенесёт).
func hardeningLoginKeys(cfg Config) (string, []sshKeyInfo) {
	if contains(cfg.Modules, "create_user") && cfg.NewUsername != "" {
		files := []string{"/root/.ssh/authorized_keys"}
		if cfg.SourceHome != "" {
			files = append(files, filepath.Join(cfg.SourceHome, ".ssh", "authorized_keys"))
		}
		files = append(files, filepath.Join("/home", cfg.NewUsername, ".ssh", "authorized_keys"))
		return cfg.NewUsername, readKeyFingerprints(files...)
	}
	return cfg.TargetUser, readKeyFingerprints(filepath.Join(cfg.TargetHome, ".ssh", "authorized_keys"))
}

// printHardeningWarning предупреждает до начала установки, что после ssh_hardening
// войти можно будет только по ключу, и показывает, по каким именно.
func printHardeningWarning(cfg Config) {
	if !contains(cfg.Modules, "ssh_hardening") {
		return
	}
	loginUser, keys := hardeningLoginKeys(cfg)

	fmt.Println(warnStyle.Render("⚠ Харденинг SSH: вход под root и по паролю перестанет работать со ВСЕХ компьютеров."))
	fmt.Println(warnStyle.Render(fmt.Sprintf("  Войти по SSH (и открыть туннель для RDP) можно будет как %s, порт %s, только с этими ключами:", loginUser, cfg.SSHPort)))
	if len(keys) == 0 {
		fmt.Println(warnStyle.Render("    (ключей не найдено)"))
	}
	for _, k := range keys {
		line := fmt.Sprintf("    %s  %s", k.Fingerprint, k.Type)
		if k.Comment != "" {
			line += "  " + k.Comment
		}
		fmt.Println(line)
	}
	fmt.Println(dimStyle.Render("  Отпечаток ключа на своём компьютере: ssh-keygen -lf ~/.ssh/id_ed25519.pub (или id_rsa.pub)."))
	fmt.Println(dimStyle.Render(fmt.Sprintf("  Ключ другого компьютера, которого нет в списке, добавьте в ~%s/.ssh/authorized_keys до отключения текущей сессии.", loginUser)))
	if contains(cfg.Modules, "fail2ban_ufw") {
		fmt.Println(dimStyle.Render(fmt.Sprintf("  Повторные попытки входа по-старому (root, пароль, чужой ключ) приведут к бану IP в fail2ban на %s.", f2bBanTime)))
	}
	fmt.Println()
}

// fail2banInUse — включён ли бан SSH в этом запуске или уже на сервере.
func fail2banInUse(cfg Config) bool {
	return contains(cfg.Modules, "fail2ban_ufw") || serviceActive("fail2ban")
}

// printFail2banHint объясняет, почему подключение может «зависнуть», и как снять бан.
func printFail2banHint(cfg Config) {
	if !fail2banInUse(cfg) {
		return
	}
	fmt.Printf("  Если ssh висит без ответа или пишет \"Connection timed out\", ваш IP мог попасть в бан fail2ban\n")
	fmt.Printf("  (%d неудачных входов за %s, например под root или по паролю, дают бан на %s). Снять бан на сервере:\n", f2bMaxRetry, f2bFindTime, f2bBanTime)
	fmt.Println("       sudo fail2ban-client status sshd                 # список забаненных IP")
	fmt.Println("       sudo fail2ban-client set sshd unbanip <ВАШ_IP>")
}
