module github.com/gofiber/dotgithub/actions/api-docs

go 1.25.0

// Rendering follows go/doc and go/printer, so this version decides the generated text in every repository.
toolchain go1.27.5

require github.com/stretchr/testify v1.12.1

require go.yaml.in/yaml/v3 v3.0.5 // indirect
