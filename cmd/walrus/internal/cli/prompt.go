package cli

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// Prompter - минимальный stdin-диалог на bufio.Scanner.
// Внешние библиотеки не нужны: весь интерактив сводится к "да/нет" и строке команды.
type Prompter struct {
	sc  *bufio.Scanner
	out io.Writer
}

func NewPrompter(in io.Reader, out io.Writer) *Prompter {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return &Prompter{sc: sc, out: out}
}

// Ask задаёт вопрос и возвращает обрезанный ответ строкой.
func (p *Prompter) Ask(question string) (string, error) {
	if question != "" {
		fmt.Fprint(p.out, question)
	}
	if !p.sc.Scan() {
		if err := p.sc.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return strings.TrimSpace(p.sc.Text()), nil
}

// AskYesNo: пустой ввод трактуется как def.
func (p *Prompter) AskYesNo(question string, def bool) (bool, error) {
	suffix := " [y/N]: "
	if def {
		suffix = " [Y/n]: "
	}
	ans, err := p.Ask(question + suffix)
	if err != nil {
		if err == io.EOF {
			return def, nil
		}
		return false, err
	}
	switch strings.ToLower(ans) {
	case "":
		return def, nil
	case "y", "yes", "да", "д":
		return true, nil
	case "n", "no", "нет", "н":
		return false, nil
	}
	return def, nil
}
