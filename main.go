package main

import (
	"archive/zip"
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const steamID64Base = 76561197960265728

type account struct {
	ID64       uint64
	Name       string
	MostRecent bool
	Timestamp  int64
}

func (a account) id3() string { return strconv.FormatUint(a.ID64-steamID64Base, 10) }

type env struct {
	steam     string
	gameCfg   string // может быть пустым, если игра не найдена
	backupDir string
	accounts  []account // текущий аккаунт первым
}

func (e *env) userCfg(a account) string {
	return filepath.Join(e.steam, "userdata", a.id3(), "730", "local", "cfg")
}

// ---------- запуск ----------

func main() {
	syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleOutputCP").Call(65001)
	in := bufio.NewReader(os.Stdin)

	e, err := detect()
	if err != nil {
		fmt.Println("Ошибка:", err)
		pause(in)
		return
	}

	cur := e.accounts[0]
	fmt.Println("=== CS2 Config Backup ===")
	fmt.Printf("Steam:    %s\n", e.steam)
	fmt.Printf("Аккаунт:  %s (%s)\n", cur.Name, cur.id3())
	if e.gameCfg == "" {
		fmt.Println("Папка game\\csgo\\cfg не найдена — кастомные .cfg из неё сохраняться не будут.")
	}
	fmt.Printf("Бэкапы:   %s\n", e.backupDir)

	for {
		fmt.Println("\n1) Сделать бэкап\n2) Восстановить бэкап\n3) Выход")
		switch ask(in, "> ") {
		case "1":
			cmdBackup(e, cur)
		case "2":
			cmdRestore(e, in)
		case "3":
			return
		}
	}
}

func cmdBackup(e *env, acc account) {
	path, n, err := doBackup(e, acc, "")
	if err != nil {
		fmt.Println("Ошибка бэкапа:", err)
		return
	}
	fmt.Printf("Готово: %s (файлов: %d)\n", filepath.Base(path), n)
}

func cmdRestore(e *env, in *bufio.Reader) {
	list := listBackups(e.backupDir)
	if len(list) == 0 {
		fmt.Println("Бэкапов пока нет.")
		return
	}
	fmt.Println("\nДоступные бэкапы (новые сверху):")
	for i, b := range list {
		fmt.Printf("%3d) %s  [%.1f КБ]\n", i+1, strings.TrimSuffix(b.Name(), ".zip"), float64(b.Size())/1024)
	}
	idx, err := strconv.Atoi(ask(in, "Номер бэкапа (Enter — отмена): "))
	if err != nil || idx < 1 || idx > len(list) {
		fmt.Println("Отмена.")
		return
	}
	zipPath := filepath.Join(e.backupDir, list[idx-1].Name())

	target := e.accounts[0]
	if len(e.accounts) > 1 {
		fmt.Println("\nКуда восстановить:")
		for i, a := range e.accounts {
			mark := ""
			if i == 0 {
				mark = "  <- текущий"
			}
			fmt.Printf("%3d) %s (%s)%s\n", i+1, a.Name, a.id3(), mark)
		}
		if s := ask(in, "Номер аккаунта (Enter — текущий): "); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > len(e.accounts) {
				fmt.Println("Отмена.")
				return
			}
			target = e.accounts[n-1]
		}
	}

	if cs2Running() {
		fmt.Println("CS2 запущена. Закройте игру и повторите.")
		return
	}
	fmt.Printf("\nКонфиг аккаунта %s будет перезаписан. Продолжить? (y/N): ", target.Name)
	if strings.ToLower(ask(in, "")) != "y" {
		fmt.Println("Отмена.")
		return
	}

	if dirExists(e.userCfg(target)) {
		if p, _, err := doBackup(e, target, "_before-restore"); err == nil {
			fmt.Println("Текущий конфиг сохранён:", filepath.Base(p))
		} else {
			fmt.Println("Не удалось сделать страховочный бэкап:", err)
			return
		}
	}

	n, skipped, err := doRestore(e, zipPath, target)
	if err != nil {
		fmt.Println("Ошибка восстановления:", err)
		return
	}
	fmt.Printf("Восстановлено файлов: %d\n", n)
	if skipped > 0 {
		fmt.Printf("Пропущено (нет папки game\\csgo\\cfg): %d\n", skipped)
	}
	fmt.Println("Если Steam Cloud откатит настройки — отключите облако для CS2 (Свойства игры -> Общие).")
}

// ---------- бэкап / восстановление ----------

var badChars = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]`)

func safeName(s string) string {
	s = strings.Trim(badChars.ReplaceAllString(s, "_"), " .")
	if s == "" {
		s = "steam"
	}
	return s
}

func doBackup(e *env, acc account, suffix string) (string, int, error) {
	src := e.userCfg(acc)
	if !dirExists(src) {
		return "", 0, fmt.Errorf("не найдена папка %s", src)
	}
	if err := os.MkdirAll(e.backupDir, 0o755); err != nil {
		return "", 0, err
	}
	name := fmt.Sprintf("%s-%s%s.zip", safeName(acc.Name), time.Now().Format("02-01-2006-15-04-05"), suffix)
	out := filepath.Join(e.backupDir, name)

	f, err := os.Create(out)
	if err != nil {
		return "", 0, err
	}
	zw := zip.NewWriter(f)

	total, err := addDir(zw, src, "userdata")
	if err == nil && e.gameCfg != "" {
		var n int
		n, err = addDir(zw, e.gameCfg, "game")
		total += n
	}
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	f.Close()
	if err != nil {
		os.Remove(out)
		return "", 0, err
	}
	return out, total, nil
}

func addDir(zw *zip.Writer, src, prefix string) (int, error) {
	count := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(src, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name = prefix + "/" + filepath.ToSlash(rel)
		h.Method = zip.Deflate
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		fin, err := os.Open(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, fin)
		fin.Close()
		if err == nil {
			count++
		}
		return err
	})
	return count, err
}

func doRestore(e *env, zipPath string, target account) (int, int, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, 0, err
	}
	defer r.Close()

	userDst := e.userCfg(target)
	restored, skipped := 0, 0

	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		var base, rel string
		switch {
		case strings.HasPrefix(f.Name, "userdata/"):
			base, rel = userDst, strings.TrimPrefix(f.Name, "userdata/")
		case strings.HasPrefix(f.Name, "game/"):
			if e.gameCfg == "" {
				skipped++
				continue
			}
			base, rel = e.gameCfg, strings.TrimPrefix(f.Name, "game/")
		default:
			continue
		}
		dst := filepath.Join(base, filepath.FromSlash(rel))
		if !strings.HasPrefix(dst, base+string(os.PathSeparator)) { // защита от zip-slip
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return restored, skipped, err
		}
		if _, err := os.Stat(dst); err == nil {
			os.Chmod(dst, 0o666) // на случай read-only
		}
		rc, err := f.Open()
		if err != nil {
			return restored, skipped, err
		}
		out, err := os.Create(dst)
		if err != nil {
			rc.Close()
			return restored, skipped, err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		out.Close()
		if err != nil {
			return restored, skipped, err
		}
		restored++
	}
	return restored, skipped, nil
}

func listBackups(dir string) []fs.FileInfo {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var res []fs.FileInfo
	for _, en := range entries {
		if en.IsDir() || !strings.HasSuffix(strings.ToLower(en.Name()), ".zip") {
			continue
		}
		if info, err := en.Info(); err == nil {
			res = append(res, info)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].ModTime().After(res[j].ModTime()) })
	return res
}

// ---------- поиск Steam / аккаунтов / игры ----------

func detect() (*env, error) {
	steam := steamPath()
	if steam == "" {
		return nil, fmt.Errorf("Steam не найден")
	}
	accs, err := parseLoginUsers(filepath.Join(steam, "config", "loginusers.vdf"))
	if err != nil {
		return nil, fmt.Errorf("не удалось прочитать loginusers.vdf: %w", err)
	}
	var valid []account
	for _, a := range accs {
		if dirExists(filepath.Join(steam, "userdata", a.id3())) {
			valid = append(valid, a)
		}
	}
	if len(valid) == 0 {
		return nil, fmt.Errorf("не найдено ни одного аккаунта в %s", filepath.Join(steam, "userdata"))
	}
	sort.SliceStable(valid, func(i, j int) bool {
		if valid[i].MostRecent != valid[j].MostRecent {
			return valid[i].MostRecent
		}
		return valid[i].Timestamp > valid[j].Timestamp
	})

	exeDir := "."
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	return &env{
		steam:     steam,
		gameCfg:   findGameCfg(steam),
		backupDir: filepath.Join(exeDir, "backups"),
		accounts:  valid,
	}, nil
}

func steamPath() string {
	if s, err := regString(`Software\Valve\Steam`, "SteamPath"); err == nil && s != "" {
		if p := filepath.FromSlash(s); dirExists(p) {
			return p
		}
	}
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} {
		if base := os.Getenv(env); base != "" {
			if p := filepath.Join(base, "Steam"); dirExists(p) {
				return p
			}
		}
	}
	return ""
}

func regString(subkey, name string) (string, error) {
	var h syscall.Handle
	k, _ := syscall.UTF16PtrFromString(subkey)
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, k, 0, syscall.KEY_READ, &h); err != nil {
		return "", err
	}
	defer syscall.RegCloseKey(h)

	n, _ := syscall.UTF16PtrFromString(name)
	var typ, size uint32
	if err := syscall.RegQueryValueEx(h, n, nil, &typ, nil, &size); err != nil {
		return "", err
	}
	buf := make([]uint16, size/2+1)
	size = uint32(len(buf) * 2)
	if err := syscall.RegQueryValueEx(h, n, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size); err != nil {
		return "", err
	}
	return syscall.UTF16ToString(buf), nil
}

var quoted = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

func unescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(s)
}

func parseLoginUsers(path string) ([]account, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var accs []account
	var cur *account
	depth := 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "{":
			depth++
			continue
		case "}":
			if depth == 2 && cur != nil {
				accs = append(accs, *cur)
				cur = nil
			}
			depth--
			continue
		}
		m := quoted.FindAllStringSubmatch(line, -1)
		switch {
		case len(m) == 1 && depth == 1:
			if id, err := strconv.ParseUint(m[0][1], 10, 64); err == nil {
				cur = &account{ID64: id}
			}
		case len(m) == 2 && depth == 2 && cur != nil:
			v := unescape(m[1][1])
			switch m[0][1] {
			case "PersonaName":
				cur.Name = v
			case "MostRecent":
				cur.MostRecent = v == "1"
			case "Timestamp":
				cur.Timestamp, _ = strconv.ParseInt(v, 10, 64)
			}
		}
	}
	return accs, nil
}

func findGameCfg(steam string) string {
	libs := []string{steam}
	if data, err := os.ReadFile(filepath.Join(steam, "steamapps", "libraryfolders.vdf")); err == nil {
		re := regexp.MustCompile(`"path"\s+"([^"]+)"`)
		for _, m := range re.FindAllStringSubmatch(string(data), -1) {
			libs = append(libs, unescape(m[1]))
		}
	}
	for _, l := range libs {
		p := filepath.Join(l, "steamapps", "common", "Counter-Strike Global Offensive", "game", "csgo", "cfg")
		if dirExists(p) {
			return p
		}
	}
	return ""
}

// ---------- утилиты ----------

func cs2Running() bool {
	out, err := exec.Command("tasklist", "/FI", "IMAGENAME eq cs2.exe", "/NH").Output()
	return err == nil && strings.Contains(strings.ToLower(string(out)), "cs2.exe")
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func ask(in *bufio.Reader, prompt string) string {
	fmt.Print(prompt)
	s, _ := in.ReadString('\n')
	return strings.TrimSpace(s)
}

func pause(in *bufio.Reader) { ask(in, "Нажмите Enter...") }
