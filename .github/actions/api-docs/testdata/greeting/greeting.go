// Package greeting is the package that README.md next to it documents.
package greeting

// Config sets how Hello greets.
type Config struct {
	// Name is who gets greeted.
	//
	// Optional. Default: "world"
	Name string
}

// ConfigDefault is used for every field left empty.
var ConfigDefault = Config{Name: "world"}

// Hello returns a greeting.
func Hello(config Config) string {
	if config.Name == "" {
		config.Name = ConfigDefault.Name
	}
	return "Hello, " + config.Name + "!"
}
