# exec.run Example

Runs short-lived commands and inspects their final result table.

## Run

```bash
go run ./examples/exec/simple_run
```

## Demonstrates

- basic command execution
- setting the working directory and environment (`env` replaces the whole environment)
- merged stderr and per-call timeout options

Requires Unix-style commands like `ls` and `sh`.
