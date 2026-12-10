# Regenerate with: vhs docs/demo.tape   (needs a local Ollama with smollm2:135m)
Output docs/demo.gif
Set Shell zsh
Set FontSize 15
Set Width 1060
Set Height 470
Set Padding 18
Set TypingSpeed 28ms
Set Theme "GitHub Dark"

Hide
Type "export PATH=$PWD:$PATH OLLAMA_GUARD_DB=/tmp/og-demo.db PROMPT='$ ' && rm -f /tmp/og-demo.db /tmp/og-demo.db-wal /tmp/og-demo.db-shm && clear"
Enter
Sleep 1s
Show

Type "ollama-guard doctor"
Sleep 400ms
Enter
Sleep 3s

Type "ollama-guard"
Sleep 400ms
Enter
Sleep 4.5s

Hide
Ctrl+C
Type "(ollama-guard > /dev/null 2>&1 &); sleep 1; KEY=$(ollama-guard keys create demo --admin | sed -n 3p | tr -d ' '); clear"
Enter
Sleep 2s
Show

Type "curl -s localhost:11435/api/tags"
Sleep 300ms
Enter
Sleep 2.5s

Type `curl -s localhost:11435/api/chat -H "Authorization: Bearer $KEY" -d '{"model":"smollm2:135m","stream":false,"messages":[{"role":"user","content":"Say hello in five words"}]}' | jq -r .message.content`
Sleep 300ms
Enter
Sleep 3.5s

Type `ollama-guard keys create alice --tpd 200k --models "smollm2*" --expires 7d`
Sleep 300ms
Enter
Sleep 3.5s

Type "clear; ollama-guard keys list"
Sleep 300ms
Enter
Sleep 5s

Hide
Type "pkill -f 'ollama-guard$'; rm -f /tmp/og-demo.db /tmp/og-demo.db-wal /tmp/og-demo.db-shm"
Enter
