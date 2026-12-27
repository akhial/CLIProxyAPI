# Codex Sound for MCP clients

This standalone stdio command lets an agent generate audio with the Sound plugin
on an eligible Codex OAuth account and hear the result. It uses the existing
CLIProxyAPI v8 management API on loopback. The OpenAI hosted plugin interface
is undocumented and can change. The proxy server needs no new routes or restart.

## Install

Build on the proxy host with the repository's Go toolchain. Install FFmpeg on
that host for listening and voice auditions.

```sh
go build -o "$HOME/.local/bin/codex-sound-mcp" ./cmd/codex-sound-mcp
```

Register the binary as a stdio MCP server named `audiogen`. Use absolute paths
and pass these arguments, adjusting the port and paths for your installation.

```text
-key-file /private/sound/management-key -output-dir /private/sound/clips -port 8317
```

Use a private key file containing only the management key or a deployment file
with a `Management key: ` line. The command runs with operator privileges.
Restrict it to trusted clients allowed to spend Sound quota on the host's
accounts. Keep the key, receipts, and output directory outside repositories.
The server supplies the OAuth credential. Tool calls can neither select another
upstream URL nor browse account history.

For T3 Code, register the server in the environment or project where the
delegates run. For an existing trusted SSH connection, use `/usr/bin/ssh`
as the command and prefix the remote command and arguments with
`-T -o BatchMode=yes -o StrictHostKeyChecking=yes user@proxy-host`.
Use a fresh session to pick up the tools. File paths refer to the proxy
host. Copy the returned WAV over SCP when working on another machine.

## Use with an audio-capable model

- Call `generate_audio` with `prompt` and `seconds` (0.1–180 in tenths).
  A generation uses account quota and can save the prompt and clip in private
  ChatGPT history. New jobs choose an available Codex account at random.
- For narration, use `list_voices` with an optional description substring
  `query` and page offset `start`. Audition a stock `voice_id` with
  `get_voice`. Pass that ID, the exact `transcript`, and the spoken
  `language` to `generate_audio` along with the direction and duration.
  Listen for missed words and mispronunciations before using a recording.
- If pending, wait as directed and call `get_audio_result` with the local
  `clip_id`. It checks the original account even after an adapter restart.
  A completed clip is served from disk. Never automatically repeat an
  uncertain generation, since the first request may have been charged.
- Keep the original stereo `audio.wav` and its matching `audio.dat` together.
  The model receives a level-adjusted 24 kHz mono preview of up to eight
  seconds. Use `listen` with `clip_id` and `offset_seconds` for later sections.
  The original WAV preserves stereo and loudness. The operator controls file
  retention by removing completed clip directories.

In Codex code mode, forward the audio block to the model. For example, with
a clip ID from the generation receipt, use the following tool call.

```js
const result = await tools.mcp__audiogen__listen({ clip_id: clipId })
for (const block of result.content) {
  if (block.type === "audio") audio(block)
  if (block.type === "text") text(block.text)
}
```
