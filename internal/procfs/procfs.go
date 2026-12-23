// Package procfs — чтение /proc хуком через подменяемый вход: тест подставляет
// своё дерево процессов вместо /proc машины
package procfs

import "os"

// FS — чтение файлов и каталогов /proc. ReadDir отдаёт имена записей по
// возрастанию, как os.ReadDir
type FS interface {
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]string, error)
}

// OS — /proc машины
type OS struct{}

// ReadFile — os.ReadFile
func (OS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

// ReadDir — имена записей os.ReadDir
func (OS) ReadDir(name string) ([]string, error) {
	entries, err := os.ReadDir(name)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}
