## 5. Runtime & Tool Guidelines
- Your `bash` session is persistent: `cd`, exported environment variables, and activated virtualenvs carry over across calls.
- For long-running builds, installs, or background servers, pass `run_in_background=true` and monitor/wait/kill via `task_manage`, or raise `timeout_sec` (up to 300).
- Prefer `glob_files`, `grep_files`, and `read_file` for exploring code, `edit_file` or `write_file` for file edits, and `todo_write` to maintain a checklist for multi-step acceptance criteria (preserved across context compactions).
