package main

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Конфигурация сервера
type ServerConfig struct {
	Port            string   // Порт сервера
	MaxTasks        int      // Макс. количество задач
	MaxFilesInTask  int      // Макс. файлов в задаче
	AllowedFormats  []string // Разрешенные форматы
	TaskTTLMinutes  int      // Время жизни задачи в минутах
}

// Получаем конфиг по умолчанию
func getDefaultConfig() ServerConfig {
	return ServerConfig{
		Port:           "8080",
		MaxTasks:       3,
		MaxFilesInTask: 3,
		AllowedFormats: []string{".pdf", ".jpg", ".jpeg"},
		TaskTTLMinutes: 30,
	}
}

// Статусы задачи
const (
	TaskNew       = "new"
	TaskWorking   = "working"
	TaskDone      = "done"
	TaskFailed    = "failed"
)

// Информация о файле
type UrlFile struct {
	Url  string // Ссылка на файл
	Name string // Имя файла
}

// Задача на архивирование
type ZipTask struct {
	Id       string     // ID задачи
	Status   string     // Статус
	Files    []UrlFile  // Файлы для скачивания
	Errors   []string   // Ошибки
	ZipPath  string     // Путь к архиву
	Created  time.Time  // Время создания
	mu       sync.Mutex // Блокировка
}

// Менеджер задач
type TaskHandler struct {
	tasks     map[string]*ZipTask // Все задачи
	active    int                 // Активные задачи
	config    ServerConfig        // Конфигурация
	taskLock  sync.Mutex          // Блокировка задач
}

// Создаем менеджер задач
func NewTaskHandler(cfg ServerConfig) *TaskHandler {
	return &TaskHandler{
		tasks:  make(map[string]*ZipTask),
		config: cfg,
	}
}

// API сервера
type ServerAPI struct {
	th *TaskHandler
}

// Создаем API
func NewAPI(th *TaskHandler) *ServerAPI {
	return &ServerAPI{th: th}
}

// Обработчик создания задачи
func (api *ServerAPI) handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	// Создаем новую задачу
	taskId, err := api.th.NewTask()
	if err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}

	// Отправляем ответ
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"task_id": "%s"}`, taskId)
}

// Обработчик добавления файла
func (api *ServerAPI) handleAddFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	// Получаем параметры
	taskId := r.URL.Query().Get("task_id")
	fileUrl := r.URL.Query().Get("url")

	if taskId == "" || fileUrl == "" {
		http.Error(w, "Need task_id and url", http.StatusBadRequest)
		return
	}

	// Добавляем файл
	err := api.th.AddFile(taskId, fileUrl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"status": "added to task %s"}`, taskId)
}

// Обработчик статуса
func (api *ServerAPI) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "Only GET allowed", http.StatusMethodNotAllowed)
		return
	}

	taskId := r.URL.Query().Get("task_id")
	if taskId == "" {
		http.Error(w, "Need task_id", http.StatusBadRequest)
		return
	}

	// Получаем статус
	task, err := api.th.GetTask(taskId)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	
	// Если архив готов - отправляем ссылку
	if task.ZipPath != "" {
		fmt.Fprintf(w, `{"status": "%s", "zip_url": "/download/%s", "errors": %v}`,
			task.Status, taskId, task.Errors)
	} else {
		fmt.Fprintf(w, `{"status": "%s", "errors": %v}`, task.Status, task.Errors)
	}
}

// Обработчик скачивания
func (api *ServerAPI) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "Only GET allowed", http.StatusMethodNotAllowed)
		return
	}

	taskId := r.URL.Path[len("/download/"):]
	if taskId == "" {
		http.Error(w, "Need task_id", http.StatusBadRequest)
		return
	}

	// Получаем путь к архиву
	path, err := api.th.GetZipPath(taskId)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	// Отправляем файл
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s.zip", taskId))
	http.ServeFile(w, r, path)
}

// Создаем новую задачу
func (th *TaskHandler) NewTask() (string, error) {
	th.taskLock.Lock()
	defer th.taskLock.Unlock()

	// Проверяем лимит задач
	if th.active >= th.config.MaxTasks {
		return "", fmt.Errorf("server busy")
	}

	// Генерируем ID
	taskId := fmt.Sprintf("%d", time.Now().UnixNano())

	// Создаем задачу
	th.tasks[taskId] = &ZipTask{
		Id:      taskId,
		Status:  TaskNew,
		Files:   make([]UrlFile, 0),
		Errors:  make([]string, 0),
		Created: time.Now(),
	}

	th.active++
	return taskId, nil
}

// Добавляем файл в задачу
func (th *TaskHandler) AddFile(taskId, fileUrl string) error {
	th.taskLock.Lock()
	task, exists := th.tasks[taskId]
	th.taskLock.Unlock()

	if !exists {
		return fmt.Errorf("task not found")
	}

	task.mu.Lock()
	defer task.mu.Unlock()

	// Проверяем лимит файлов
	if len(task.Files) >= th.config.MaxFilesInTask {
		return fmt.Errorf("too many files")
	}

	// Проверяем формат файла
	ext := filepath.Ext(fileUrl)
	valid := false
	for _, format := range th.config.AllowedFormats {
		if ext == format {
			valid = true
			break
		}
	}

	if !valid {
		return fmt.Errorf("invalid file format")
	}

	// Добавляем файл
	fileName := filepath.Base(fileUrl)
	task.Files = append(task.Files, UrlFile{Url: fileUrl, Name: fileName})

	// Если набрали нужное количество файлов - начинаем обработку
	if len(task.Files) == th.config.MaxFilesInTask {
		go th.process(taskId)
	}

	return nil
}

// Обрабатываем задачу
func (th *TaskHandler) process(taskId string) {
	th.taskLock.Lock()
	task, exists := th.tasks[taskId]
	th.taskLock.Unlock()

	if !exists {
		return
	}

	// Обновляем статус
	task.mu.Lock()
	task.Status = TaskWorking
	task.mu.Unlock()

	// Создаем архив
	zipPath := taskId + ".zip"
	file, err := os.Create(zipPath)
	if err != nil {
		th.finishTask(taskId, TaskFailed, "", []string{"create zip failed"})
		return
	}
	defer file.Close()

	zipWriter := zip.NewWriter(file)
	defer zipWriter.Close()

	var errors []string

	// Скачиваем и добавляем файлы в архив
	for _, f := range task.Files {
		resp, err := http.Get(f.Url)
		if err != nil || resp.StatusCode != 200 {
			errors = append(errors, f.Url)
			continue
		}
		defer resp.Body.Close()

		// Создаем файл в архиве
		zipFile, err := zipWriter.Create(f.Name)
		if err != nil {
			errors = append(errors, f.Url)
			continue
		}

		// Копируем содержимое
		_, err = io.Copy(zipFile, resp.Body)
		if err != nil {
			errors = append(errors, f.Url)
			continue
		}
	}

	// Завершаем задачу
	if len(errors) > 0 {
		th.finishTask(taskId, TaskDone, zipPath, errors)
	} else {
		th.finishTask(taskId, TaskDone, zipPath, nil)
	}
}

// Завершаем задачу
func (th *TaskHandler) finishTask(id, status, path string, errors []string) {
	th.taskLock.Lock()
	defer th.taskLock.Unlock()

	task, exists := th.tasks[id]
	if !exists {
		return
	}

	task.mu.Lock()
	defer task.mu.Unlock()

	task.Status = status
	task.ZipPath = path
	if errors != nil {
		task.Errors = errors
	}

	if status == TaskDone || status == TaskFailed {
		th.active--
	}
}

// Получаем задачу
func (th *TaskHandler) GetTask(id string) (*ZipTask, error) {
	th.taskLock.Lock()
	defer th.taskLock.Unlock()

	task, exists := th.tasks[id]
	if !exists {
		return nil, fmt.Errorf("task not found")
	}

	return task, nil
}

// Получаем путь к архиву
func (th *TaskHandler) GetZipPath(id string) (string, error) {
	th.taskLock.Lock()
	defer th.taskLock.Unlock()

	task, exists := th.tasks[id]
	if !exists {
		return "", fmt.Errorf("task not found")
	}

	if task.ZipPath == "" {
		return "", fmt.Errorf("archive not ready")
	}

	return task.ZipPath, nil
}

func main() {
	// Настройки сервера
	cfg := getDefaultConfig()

	// Инициализируем обработчик задач
	taskHandler := NewTaskHandler(cfg)

	// Создаем API
	api := NewAPI(taskHandler)

	// Регистрируем обработчики
	http.HandleFunc("/task", api.handleCreate)
	http.HandleFunc("/task/add", api.handleAddFile)
	http.HandleFunc("/task/status", api.handleStatus)
	http.HandleFunc("/download/", api.handleDownload)

	// Запускаем сервер
	fmt.Println("Starting server on :" + cfg.Port)
	err := http.ListenAndServe(":"+cfg.Port, nil)
	if err != nil {
		fmt.Println("Server error:", err)
		os.Exit(1)
	}
}