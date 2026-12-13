package dashboard

//go:generate go run github.com/a-h/templ/cmd/templ@v0.3.1001 generate

type TemplRuntimePolicy struct {
	Mode                     string
	RuntimeGenerationAllowed bool
	GenerateCommand          string
}

func templRuntimePolicy() TemplRuntimePolicy {
	return TemplRuntimePolicy{
		Mode:                     "checked-in-generated",
		RuntimeGenerationAllowed: false,
		GenerateCommand:          "templ generate",
	}
}
