package greeting_test

import (
	"fmt"

	"github.com/gofiber/dotgithub/actions/api-docs/testdata/greeting"
)

func ExampleHello() {
	fmt.Println(greeting.Hello(greeting.Config{}))
	// Output: Hello, world!
}
