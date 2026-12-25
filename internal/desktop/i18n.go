package desktop

import "github.com/zond-app/zond/internal/config"

type desktopStrings struct {
	menuFile             string
	menuNewWorkspace     string
	menuOpenWorkspace    string
	menuImportJSON       string
	menuExportJSON       string
	menuQuit             string
	menuHelp             string
	menuOpenLogDir       string
	menuOpenConfigDir    string
	menuOpenWorkspaces   string
	menuCheckUpdates     string
	menuAbout            string
	dlgOpenWorkspace     string
	dlgPickWorkspaceDir  string
	dlgPickProtoFiles    string
	dlgPickProtoFolder   string
	dlgPickProtoRootsOpt string
	dlgPickProtoRoots    string
	dlgPickProtoRootDir  string
	dlgPickOpenAPI       string
	dlgRebindSource      string
	dlgPickFile          string
	dlgImportJSON        string
	errDirTokenExpired   string
	errNoWorkspaceOpen   string
	errImportExpired     string
	errProtoSelectOne    string
	errProtoSessExpired  string
}

var (
	desktopStringsEN = desktopStrings{
		menuFile:             "File",
		menuNewWorkspace:     "New Workspace…",
		menuOpenWorkspace:    "Open Existing Workspace…",
		menuImportJSON:       "Import JSON…",
		menuExportJSON:       "Export JSON…",
		menuQuit:             "Quit",
		menuHelp:             "Help",
		menuOpenLogDir:       "Open Log Folder",
		menuOpenConfigDir:    "Open Settings Folder",
		menuOpenWorkspaces:   "Open Workspaces Folder",
		menuCheckUpdates:     "Check for Updates…",
		menuAbout:            "About Zond",
		dlgOpenWorkspace:     "Select Zond workspace folder",
		dlgPickWorkspaceDir:  "Select folder for new workspace",
		dlgPickProtoFiles:    "Select .proto files",
		dlgPickProtoFolder:   "Select folder with .proto contracts",
		dlgPickProtoRootsOpt: "Select .proto import roots (optional — Cancel to skip)",
		dlgPickProtoRoots:    "Select .proto import roots (Cancel to skip)",
		dlgPickProtoRootDir:  "Select .proto import root folder",
		dlgPickOpenAPI:       "Select Swagger / OpenAPI file",
		dlgRebindSource:      "Bind local source files",
		dlgPickFile:          "Select file",
		dlgImportJSON:        "Import Zond JSON collection",
		errDirTokenExpired:   "folder selection expired; please choose the folder again",
		errNoWorkspaceOpen:   "no workspace is open",
		errImportExpired:     "import session expired; please pick the file again",
		errProtoSelectOne:    "select at least one .proto file or folder",
		errProtoSessExpired:  "proto source setup session expired; please reopen the window",
	}

	desktopStringsRU = desktopStrings{
		menuFile:             "Файл",
		menuNewWorkspace:     "Новый workspace…",
		menuOpenWorkspace:    "Открыть существующий workspace…",
		menuImportJSON:       "Импорт JSON…",
		menuExportJSON:       "Экспорт JSON…",
		menuQuit:             "Выход",
		menuHelp:             "Справка",
		menuOpenLogDir:       "Открыть журнал",
		menuOpenConfigDir:    "Открыть папку настроек",
		menuOpenWorkspaces:   "Открыть папку workspaces",
		menuCheckUpdates:     "Проверить обновления…",
		menuAbout:            "О программе Zond",
		dlgOpenWorkspace:     "Выберите папку workspace Zond",
		dlgPickWorkspaceDir:  "Выберите папку для нового workspace",
		dlgPickProtoFiles:    "Выберите .proto файлы",
		dlgPickProtoFolder:   "Выберите папку с .proto контрактами",
		dlgPickProtoRootsOpt: "Выберите корни импортов .proto (необязательно — Отмена пропустит)",
		dlgPickProtoRoots:    "Выберите корни импортов .proto (Отмена пропустит)",
		dlgPickProtoRootDir:  "Выберите папку корня импортов .proto",
		dlgPickOpenAPI:       "Выберите Swagger / OpenAPI файл",
		dlgRebindSource:      "Привязать локальные файлы источника",
		dlgPickFile:          "Выберите файл",
		dlgImportJSON:        "Импорт коллекции Zond JSON",
		errDirTokenExpired:   "выбор папки устарел; выберите папку заново",
		errNoWorkspaceOpen:   "workspace не открыт",
		errImportExpired:     "сессия импорта устарела; выберите файл заново",
		errProtoSelectOne:    "выберите хотя бы один .proto файл или папку",
		errProtoSessExpired:  "сессия настройки proto-источника устарела; откройте окно заново",
	}
)

func stringsForLang(lang string) desktopStrings {
	if lang == config.LanguageRu {
		return desktopStringsRU
	}
	return desktopStringsEN
}
