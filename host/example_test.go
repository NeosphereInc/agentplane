package host_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/host"
)

func ExampleOpen() {
	ctx := context.Background()
	cfg, err := host.LoadConfig(strings.NewReader(`{"name":"writer","model":"example-model"}`))
	if err != nil {
		panic(err)
	}
	runtime, err := host.Open(ctx, cfg)
	if err != nil {
		panic(err)
	}
	defer runtime.Close()
	client := engine.NewLocalClient()
	writer, err := runtime.AddTo(client)
	if err != nil {
		panic(err)
	}
	fmt.Println(writer.Name())
	// Output: writer
}
