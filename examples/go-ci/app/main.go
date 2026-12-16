package main

import "fmt"

// version is what the demo binary reports; the test pins it so a regression
// fails the pipeline's test stage.
const version = "1.0.0"

func greeting() string {
	return "hello from basalt CI v" + version
}

func main() {
	fmt.Println(greeting())
}
