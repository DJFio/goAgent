package main

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Контекст — ответ на вопрос «кто ты и что умеешь».
// Он не едет с каждым сердцебиением: связка через Диск медленная,
// а этот текст нужен, только когда кто-то собирает следующее задание.

type actionInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type routineInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Allowed     bool   `json:"allowed"`
}

type agentContext struct {
	Agent            string         `json:"agent"`
	Version          string         `json:"version"`
	MachineID        string         `json:"machine_id"`
	Host             string         `json:"host"`
	GOOS             string         `json:"goos"`
	GOARCH           string         `json:"goarch"`
	PollIntervalSec  int            `json:"poll_interval_sec"`
	Actions          []actionInfo   `json:"actions"`
	Allowlist        []string       `json:"allowlist"`
	Routines         []routineInfo  `json:"routines"`
	AllowlistPending *allowlistDiff `json:"allowlist_pending,omitempty"`
	AutoBackupRepos  []string       `json:"auto_backup_repos,omitempty"`
	AutoBackupHours  int            `json:"auto_backup_hours,omitempty"`
	FolderAllow      bool           `json:"folder_allow"`
	AllowDirs        []string       `json:"allow_dirs,omitempty"`
	Reply            string         `json:"reply"`
}

func buildContext(c *Config) *agentContext {
	host, _ := os.Hostname()
	ctx := &agentContext{
		Agent:           "goagent",
		Version:         version,
		MachineID:       c.MachineID,
		Host:            host,
		GOOS:            runtime.GOOS,
		GOARCH:          runtime.GOARCH,
		PollIntervalSec: c.PollIntervalSec,
		Actions: []actionInfo{
			{Name: "context", Description: "этот ответ. Поле allowlist — единственный список имён для shell на этой машине"},
			{Name: "shell", Description: "command — массив argv, первый элемент только из allowlist. Без оболочки. stdout_tail — последние 4000 байт"},
			{Name: "routine", Description: "поле routine — имя из routines, args — JSON на stdin. stdout_tail — последние 8000 байт"},
			{Name: "file", Description: "op upload, download или publish. local — путь на машине, remote — disk:/путь. publish нужен только remote, в ответе public_url. Не через shell. Опрос не держит: отчёт когда файл дойдёт"},
		},
		Allowlist: append([]string(nil), c.Allowlist...),
		Routines:  installedRoutines(filepath.Join(c.WorkDir, "plugins")),
		Reply: "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания. Следующий способ — только если предыдущий не отвечает. " +
			"id задания равен имени файла без .json. Отчёт: results/" + c.MachineID +
			"/<id>.result.json, обычно через один опрос (" + strconv.Itoa(c.PollIntervalSec) +
			" с). Тот же путь второй раз не выполняется. " +
			"shell: command — массив argv, command[0] только из allowlist этого ответа. Пайп, &&, cd и перенаправление не работают, каталог — поле cwd. " +
			"Запись вне cwd и сеть программы запоминаются после одного согласия. sh -c, swift -e, find -exec, git -c и ProxyCommand спрашиваются каждый раз. shell_off убирает инструмент. " +
			"Имени нет в списке — error «command not in allowlist», программа не запускалась. Битое JSON — error «invalid task json», программа не запускалась. " +
			"stdout_tail shell — последние " + strconv.Itoa(shellStdoutLimit) + " байт, рутины — последние " + strconv.Itoa(routineStdoutLimit) +
			" байт, stderr_tail — последние " + strconv.Itoa(stderrLimit) + " байт. " +
			"file опрос не держит: задание лежит в tasks/, пока файл едет, last_seen обновляется, второе такое задание не клади. " +
			"Шаги для агента лежат на Диске в agents/, README людям. Токен в этот ответ не входит. " +
			"Путь тома — один вызов disks, не поиск по системе. " +
			"Кодирование файла — handbrake, не shell. " +
			"Несколько шагов подряд — одно задание chain: handbrake, затем file upload. " +
			"Вместо серии вопросов о диске, логе и очереди — один вызов digest или transfer-status. " +
			"render-watch говорит, идёт ли рендер. Финал и ошибка пишут уведомление, цепочку само не ставят. " +
			"Чтение файла по строкам — read. Отрицательный offset читает с конца. Поиск фразы — search. " +
			"Список файлов на Диске — disk: последние загруженные, изменённые или большие. Скачивание каждого пути — file. " +
			"Публичная ссылка disk.yandex.ru или yadi.sk — public. local как у file, пустое место — download_dir, по умолчанию ~/Downloads. Оба пути проверяются так же, как путь file. Каждый файл берёт слот загрузки. " +
			"Сверка папки на машине и на Диске — compare: имя и размер, файлы не копируются. " +
			"Пробел по краям пути Диска снимается, отчёт пишет имя, которое использовалось. " +
			"Если stdout длиннее предела, первая строка говорит, сколько байт показано. Полный текст задания читается tasks/result с offset и limit. " +
			"В _status.json поля tasks, slow и update: false — эта служба выключена, файл не клади. Обе slow и tasks выключены — _status.json не пишется.",
	}
	if serviceWanted(c, "web") {
		ctx.Reply += " Веб-интерфейс: http://" + c.webListen() + "."
	}
	if len(c.AutoBackupRepos) > 0 {
		ctx.AutoBackupRepos = append([]string(nil), c.AutoBackupRepos...)
		ctx.AutoBackupHours = c.AutoBackupHours
	}
	ctx.FolderAllow = c.FolderAllow
	if c.FolderAllow {
		ctx.AllowDirs = append([]string(nil), c.AllowDirs...)
		if ctx.AllowDirs == nil {
			ctx.AllowDirs = []string{}
		}
		list := "список пуст"
		if len(ctx.AllowDirs) > 0 {
			list = strings.Join(ctx.AllowDirs, ", ")
		}
		ctx.Reply += " folder_allow включён. Открыты только папки: " + list + ". Другой путь — path is not allowed. Список тот же в goagent://folders. "
	} else {
		ctx.Reply += " folder_allow выключен. Открыт компьютер, кроме config и restricted. "
	}
	if p, err := loadPending(c); err == nil {
		ctx.AllowlistPending = &allowlistDiff{Description: p.Description, Add: p.Add, Remove: p.Remove}
	}
	if ctx.Allowlist == nil {
		ctx.Allowlist = []string{}
	}
	return ctx
}

// routineID — имя для поля routine. Чужой -os-arch на этой машине не запускается.
func routineID(file string) (string, bool) {
	if strings.HasSuffix(file, ".sha256") || strings.HasSuffix(file, ".plugin.json") || strings.HasPrefix(file, ".") {
		return "", false
	}
	if plat, ok := pluginPlatform(file); ok {
		if plat != runtime.GOOS+"-"+runtime.GOARCH {
			return "", false
		}
		name := strings.TrimSuffix(file, "-"+plat)
		return name, name != ""
	}
	return file, true
}

func installedRoutines(dir string) []routineInfo {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []routineInfo{}
	}
	byName := map[string]routineInfo{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ok := routineID(e.Name())
		if !ok {
			continue
		}
		info := routineInfo{Name: name, Kind: "routine", Allowed: pluginAllowedDir(dir, name)}
		if m, ok := loadPlugin(dir, name); ok {
			info.Description = m.Description
			if m.Kind == "service" {
				info.Kind = "service"
			}
		}
		byName[name] = info
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]routineInfo, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}
