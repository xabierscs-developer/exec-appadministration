package compose

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os/exec"
	"time"
)

// Cmd es un comando ya resuelto: binario + argumentos. Nunca pasa por shell.
type Cmd struct {
	Name  string
	Args  []string
	Stdin string
	Env   []string // se añade al entorno del proceso
}

type Output struct {
	Stdout []byte
	Stderr []byte
}

// CommandRunner es la única vía de ejecución de procesos; se sustituye en tests.
type CommandRunner interface {
	Run(ctx context.Context, c Cmd) (Output, error)
	// Stream ejecuta c y entrega stdout+stderr línea a línea hasta que termina o se cancela ctx.
	Stream(ctx context.Context, c Cmd, onLine func(line string)) error
}

type ExecRunner struct{ ExtraEnv []string }

func (r ExecRunner) build(ctx context.Context, c Cmd) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = append(append(cmd.Environ(), r.ExtraEnv...), c.Env...)
	cmd.WaitDelay = 5 * time.Second
	if c.Stdin != "" {
		cmd.Stdin = bytes.NewBufferString(c.Stdin)
	}
	return cmd
}

func (r ExecRunner) Run(ctx context.Context, c Cmd) (Output, error) {
	cmd := r.build(ctx, c)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	return Output{Stdout: o.Bytes(), Stderr: e.Bytes()}, err
}

func (r ExecRunner) Stream(ctx context.Context, c Cmd, onLine func(string)) error {
	cmd := r.build(ctx, c)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { err := cmd.Wait(); _ = pw.Close(); done <- err }()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		onLine(sc.Text())
	}
	_ = pr.Close()
	err := <-done
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
