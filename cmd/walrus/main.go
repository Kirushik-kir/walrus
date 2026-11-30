// Walrus - тренажёр для PostgreSQL DBA.
//
// Тонкая точка входа: вся логика CLI живёт в cmd/walrus/internal/cli, чтобы
// main нельзя было случайно заимпортить и чтобы пакет cli тестировался.
package main

import "github.com/luthorwa/walrus/cmd/walrus/internal/cli"

func main() {
	cli.Execute()
}
