package main

import (
	"fmt"
	"os"
)

func version() string { return "development" }

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(version())
		return
	}
	fmt.Println("hello")
}
