package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
)

// threadProbe показывает, чего ждёт в ядре поток проверки скиллов. Запись
// файла состояния на месте стояла до 2,5 с без долгих коммитов btrfs и без
// пауз диска дольше 0,6 с (тикет hook-skills-stage-slow-1205): по строке
// с состоянием потока и его wchan видно, где именно стоит системный вызов.
// Стек ядра (/proc/…/stack) требует root, wchan и stat своего процесса — нет
type threadProbe struct {
	tid atomic.Int32
}

// pin закрепляет горутину за потоком ОС, чтобы её системные вызовы шли в
// известном потоке; release снимает закрепление и пробу
func (p *threadProbe) pin() (release func()) {
	runtime.LockOSThread()
	p.tid.Store(int32(syscall.Gettid()))
	return func() {
		p.tid.Store(0)
		runtime.UnlockOSThread()
	}
}

// wait — «состояние wchan» закреплённого потока, например «D
// folio_wait_bit_common»; пусто, если поток не закреплён или уже отпущен.
// Чтение гоняется с release: поток мог как раз освободиться, тогда строка
// описывает его следующий миг, что для диагностики допустимо
func (p *threadProbe) wait() string {
	tid := p.tid.Load()
	if tid == 0 {
		return ""
	}
	dir := fmt.Sprintf("/proc/self/task/%d/", tid)
	state := "?"
	if stat, err := os.ReadFile(dir + "stat"); err == nil {
		// Имя потока в скобках может содержать пробелы: состояние — первое
		// поле после последней «)»
		if i := strings.LastIndexByte(string(stat), ')'); i >= 0 {
			if fields := strings.Fields(string(stat[i+1:])); len(fields) > 0 {
				state = fields[0]
			}
		}
	}
	wchan := "?"
	if data, err := os.ReadFile(dir + "wchan"); err == nil && len(data) > 0 {
		wchan = strings.TrimSpace(string(data))
	}
	return state + " " + wchan
}
