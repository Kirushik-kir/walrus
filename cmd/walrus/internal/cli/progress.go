package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/luthorwa/walrus/internal/engine"
)

const (
	progressBarWidth = 10
	progressInterval = 120 * time.Millisecond
)

// Кадры фиксированной ширины: после эмодзи всегда шесть символов, поэтому
// строка не дёргается при перерисовке.
var walrusWaves = []string{
	"🦭 ~ ~ ~",
	"🦭 ~ ~  ",
	"🦭 ~    ",
	"🦭 ~ ~  ",
}

// progressUI перерисовывает одну строку в TTY. В pipe, логах и тестах
// (bytes.Buffer) прогресс отключается, чтобы не засорять вывод escape-кодами.
//
// Один progressUI живёт на весь run: фазы inject/detect и Recheck запускаются
// последовательно, поэтому активная строка всегда одна. Логи движка идут через
// LogWriter, чтобы debug-сообщения не приклеивались к прогресс-бару и не
// затирались следующей перерисовкой.
type progressUI struct {
	out     io.Writer
	enabled bool

	mu     sync.Mutex
	active bool
	line   string
	render func(elapsed time.Duration, frame int) string
	start  time.Time
	frame  int
	stop   chan struct{}
	done   chan struct{}
}

func newProgressUI(out io.Writer) *progressUI {
	return &progressUI{out: out, enabled: isTerminalWriter(out)}
}

func (u *progressUI) Enabled() bool { return u.enabled }

// Start запускает отрисовку и возвращает идемпотентную функцию остановки.
func (u *progressUI) Start(render func(elapsed time.Duration, frame int) string) func() {
	if !u.enabled {
		return func() {}
	}

	u.mu.Lock()
	u.active = true
	u.render = render
	u.start = time.Now()
	u.frame = 0
	u.line = render(0, 0)
	u.drawLocked()
	stop := make(chan struct{})
	done := make(chan struct{})
	u.stop = stop
	u.done = done
	u.mu.Unlock()

	go u.loop(stop, done)

	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
			u.mu.Lock()
			if u.active {
				u.active = false
				fmt.Fprint(u.out, "\r\033[K")
			}
			u.mu.Unlock()
		})
	}
}

func (u *progressUI) loop(stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			u.mu.Lock()
			if u.active {
				u.frame++
				u.line = u.render(time.Since(u.start), u.frame)
				u.drawLocked()
			}
			u.mu.Unlock()
		}
	}
}

// Redraw перерисовывает текущую строку немедленно. Нужен, когда меняется фаза
// или inject-шаг: иначе короткий шаг может не попасть ни в один тик таймера.
func (u *progressUI) Redraw() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active || u.render == nil {
		return
	}
	u.line = u.render(time.Since(u.start), u.frame)
	u.drawLocked()
}

func (u *progressUI) drawLocked() {
	fmt.Fprintf(u.out, "\r\033[K%s", u.line)
}

// LogWriter оборачивает поток логов: активная строка прогресса стирается,
// сообщение печатается целиком, затем прогресс рисуется заново.
func (u *progressUI) LogWriter(w io.Writer) io.Writer {
	if !u.enabled {
		return w
	}
	return &progressLogWriter{ui: u, w: w}
}

type progressLogWriter struct {
	ui *progressUI
	w  io.Writer
}

func (l *progressLogWriter) Write(p []byte) (int, error) {
	u := l.ui
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.active {
		fmt.Fprint(u.out, "\r\033[K")
	}
	n, err := l.w.Write(p)
	if u.active {
		u.drawLocked()
	}
	return n, err
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// runProgress обновляется из Engine.Run и рисует inject/detect.
type runProgress struct {
	mu           sync.Mutex
	stage        string
	index        int
	total        int
	step         engine.ProgressEvent
	stageStarted time.Time
	onChange     func()
}

func newRunProgress(total int, onChange func()) *runProgress {
	return &runProgress{total: total, stageStarted: time.Now(), onChange: onChange}
}

func (p *runProgress) Update(ev engine.ProgressEvent) {
	p.mu.Lock()
	if ev.Stage != p.stage {
		p.stageStarted = time.Now()
	}
	p.stage = ev.Stage
	p.index = ev.Index
	p.total = ev.Total
	p.step = ev
	p.mu.Unlock()

	if p.onChange != nil {
		p.onChange()
	}
}

func (p *runProgress) Line(_ time.Duration, frame int) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	waves := walrusWave(frame)
	switch p.stage {
	case engine.ProgressStageDetect:
		elapsed := time.Since(p.stageStarted)
		return fmt.Sprintf("%s  Морж ждёт, когда треснет лёд... %s",
			waves, formatSeconds(int(elapsed.Seconds())))
	case engine.ProgressStageInject:
		detail := ""
		if p.step.Step.Type != "" {
			detail = fmt.Sprintf("  · inject: %s → %s", p.step.Step.Type, p.step.Step.Target)
		}
		return fmt.Sprintf("%s  Морж ломает лёд  %s  %d/%d%s",
			waves, progressBar(p.index, p.total, progressBarWidth), p.index, p.total, detail)
	default:
		return fmt.Sprintf("%s  Морж выходит на лёд...", waves)
	}
}

func recheckLine(elapsed, timeout time.Duration, frame int) string {
	percent := 0
	if timeout > 0 {
		percent = int(elapsed * 100 / timeout)
	}
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	return fmt.Sprintf("%s  Морж проверяет полынью  %s  %d%%  %s/%s",
		walrusWave(frame),
		progressBar(percent, 100, progressBarWidth),
		percent,
		formatSeconds(int(elapsed.Seconds())),
		formatSeconds(int(timeout.Seconds())),
	)
}

func walrusWave(frame int) string {
	return walrusWaves[frame%len(walrusWaves)]
}

func progressBar(done, total, width int) string {
	if total <= 0 {
		total = 1
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	filled := done * width / total
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}
