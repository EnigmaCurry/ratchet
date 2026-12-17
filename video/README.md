# Avatar videos

Turns a script into a vertical (9:16) MP4 of Ratchet's avatars talking to each
other: synthesised voices, mouths that follow the audio, captions that light up
word by word, and cuts between the speakers.

This is a side project that lives beside the Ratchet app. It uses the app's
real avatar code (`web/avatar.js`) and the same speech servers, but it does not
need a running Ratchet server and is not part of the built binary.

```sh
cp video/.env.example video/.env     # then set the addresses for your machine
just avatar-video render video/examples/park.txt
# -> video/out/park.mp4
```

## Requirements

- Node 20 or newer, `ffmpeg` (`FFMPEG` names the binary), and Chromium or Chrome
  (`CHROME` names the binary)
- A speech server: Caramel, Phonon, or both
- Optional: Ratchet's transcription sidecar (`deploy/transcribe`), for exact
  word timing

There are no npm packages to install.

## Commands

```sh
just avatar-video render SCRIPT [-o FILE.mp4]      # the whole video
just avatar-video still SCRIPT --at 12.5           # one frame as a PNG
just avatar-video check SCRIPT                     # parse only; no servers needed
just avatar-video converse SETUP [--render]        # let language models write the script
just avatar-video studio SCRIPT [--port 3000]      # audition the speech in a browser, then render
```

| Option | Meaning |
| --- | --- |
| `-o FILE` | Output file (default `video/out/<script name>.mp4`) |
| `--from S`, `--to S` | Render only part of the script, in seconds |
| `--fps N` | Frames a second (default 30) |
| `--width N` | 360, 720 or 1080 pixels wide (default 1080, so 1080 by 1920) |
| `--no-align` | Estimate word timing; do not call the transcription server |
| `--seed N` | Seed for blinks and glances, and for Caramel's voice |
| `--crf N` | x264 quality; lower is better (default 17) |
| `--gpu` | Let Chromium use the GPU rather than software rendering |

`render` also writes `<output>.timeline.json`: every word with its start and
end time, and every shot.

## Script format

```
# A comment.
@title A walk in the park
@set seed=7 gap=300
@cast CLAUDE head=ratchet voice=caramel-2-male name=Claude color=#ffc533
@cast QWEN head=crt voice=caramel-2-female name=Qwen

CLAUDE (happy): Hello Qwen. [pause 300] [thinking] Where do you run?
QWEN: On a disk. [cut CLAUDE] He looks surprised.
  A line with no label continues the previous speaker.
[shot split]
CLAUDE: Now we are both on screen.
```

| Syntax | Meaning |
| --- | --- |
| `@title TEXT` | Shown small at the top of the picture |
| `@cast NAME key=value ...` | Declares a character (see below) |
| `@set key=value ...` | `fps`; `gap` (silence between lines, ms, default 300); `lead` and `tail` (silence at the start and end, ms); `seed` |
| `NAME:` | Starts a line for that character |
| `NAME (tone):` | Sets the tone for the line; without it the tone is `normal` |
| `[tone]` | Switches tone from that point to the end of the line |
| `[pause N]` | N milliseconds of silence |
| `[cut NAME]` | From the next word, show that character alone (a reaction shot) |
| `@say WORD = how to say it` | A pronunciation for this script only (see Pronunciations) |
| `[shot split]`, `[shot solo]` | Two characters on screen with the captions between them, or one at a time |

Cast options:

| Key | Meaning |
| --- | --- |
| `head` | The avatar: `ratchet`, `cyber`, `goldeneye`, `paddle`, `oscilloscope`, `crt`, `echo`, `nixie`, `trace`, `crease`, `axiom`, `shader` |
| `voice` | A voice of the speech server, e.g. `caramel-2-male`, or a Phonon voice |
| `name` | The name on screen (default: the label) |
| `color` | Colour of the character's captions |
| `config={...}` | The avatar's `avatar_config` JSON, as a bot row holds it. Must come last on the line |

Tones are `normal`, `thinking`, `happy`, `excited`, `serious` and `shout`. Only
Caramel voices act on them.

Each new line cuts to its speaker. A tag on a line of its own belongs to the
line before it, and takes effect when that line ends. In a split shot the
listener is dimmed.

Scripts written for the two-voice player this grew out of work unchanged: `MAN`
and `WOMAN` (or `MALE` and `FEMALE`) are a built-in cast.

## Studio: auditioning the speech

The speech model is uneven: the same words come out well on one try and badly
on the next. The studio is a local web page for sorting that out before the
video is rendered.

```sh
just avatar-video studio video/examples/park.txt --port 3000
# studio: http://127.0.0.1:3000/
```

It makes a first pass of all the speech, then shows:

- **A live preview.** The same stage the renderer films, played in your browser
  in real time with the audio. Nothing is rendered for it, so it is ready as
  soon as the speech is, and it follows every change.
- **A timeline** with one lane per character and a block per speech clip.
  Click a block to hear it; click empty space to move the playhead.
- **The clips**, in order. A clip is one request to the speech server: a line,
  or a part of a line where the tone changes. For each:
  - **Play** plays just that clip in the preview, and becomes **Stop** while
    it plays.
  - **Re-roll (bad)** asks for a new reading and plays it when it arrives.
  - **Lock (good)** keeps the reading. A locked clip cannot be re-rolled until
    it is unlocked.
  - **‹ take n of m ›** goes back to an earlier reading. Every take is kept.
- **Re-roll unlocked** re-rolls every clip that is not locked, and **Lock all**
  locks them all.
- **Final render** renders the MP4 in the background (to `video/out/`, or the
  `-o` file) with a progress bar, and then links to it. `--width`, `--crf`,
  `--fps` and `--gpu` apply to it.
- **Edit** (or `E`) on a clip changes its words and its style (tone). It
  rewrites that clip's line in the script file, on one row; tags such as
  `[pause 500]` and `[cut NAME]` can be typed in the text. An edited clip is a
  new clip: it gets new takes, and the old takes and lock do not carry over.
- Each clip shows how loud its speech is. The Caramel voices, the female one
  most, sometimes read a whole take in a whisper; a take under -25 dB is
  marked **quiet**, and a re-roll that comes out quiet is retried up to three
  more times, keeping the loudest. Set `QUIET_DB` to move the mark.
- **Pronunciations** edits how words are spelled for the voice (see below).
- **Reload script** reads the script file again after you edit it; the studio
  also notices by itself within a couple of seconds. Clips whose words did not
  change keep their takes and locks.

Keys: `↑` `↓` choose a clip, `Space` plays or stops it, `L` locks, `R` re-rolls,
`P` previews the whole video.

The choices are saved beside the script as `<script>.takes.json`, and
`render` uses them, so a later `just avatar-video render` gives the video you
approved. A re-roll is a new random seed for that clip; on Caramel a seed
always gives the same audio. Without a takes file each clip's seed follows
from the script's `seed` and the clip's words.

The studio listens on `127.0.0.1` only and has no login.

### In a Ratchet Pod

The studio is made to run in a Pod and be used through
[Pod Preview](../docs/setup.md#pod-preview): start it in the Pod's terminal,
open **🌐 Preview**, and enter the port. The Pod needs:

- this repository and Node 20 or newer;
- Chromium: the sandbox image's `ratchet-chromium` is found automatically;
- `ffmpeg` for the final render (the preview and auditions work without it).
  The sandbox image has it; a Pod whose image predates that needs the image
  rebuilt (`just sandbox-image`, or `just install`) and its container
  restarted;
- network access to the speech server, and its address and key in `video/.env`.

## Rendering on another machine

The studio can run where the voices are (a Ratchet Pod) while the pictures are
drawn where the processors are. `film` takes a studio's finished sound and
timing, with the takes chosen there, and only draws: it makes no speech and
needs no speech server.

```
node video/cli.mjs film ssh://video.ratchet:3000 -o film.mp4
```

The source is a running studio (`http://host:port`, or `ssh://host[:port]` to
reach one through SSH) or a folder saved earlier with `--save DIR`.

## Rendering in parallel

Photographing a frame takes the browser about a tenth of a second at full
size, whatever is in it, so `render`, `film` and the studio's Final render cut
the film into parts and draw several at once, each in its own browser. A cut
falls only where a change of shot leaves nobody from the old picture in the
new one, so no character's motion is seen to restart. `--jobs N` sets how many
browsers run (default: a third of the processors, at most 10). The parts are
planned from the timeline alone, so the count does not change the film.

## Voices through Ratchet

In a Ratchet Pod, switch on **Pod Settings → Access → Allow speech from this
Pod** and the tool can use every voice the Ratchet server has, with nothing to
configure: Ratchet keeps a relay on the Pod's loopback
(see `docs/pod-speech.md`). `node video/cli.mjs voices` lists them.

A voice is spoken through Ratchet when no server is set for it: any
non-Caramel voice without `PHONON_URL`, and the Caramel voices without
`CARAMEL_URL`. Through Ratchet there is no seed, so a take cannot be made
again once its cached audio is gone; with `CARAMEL_URL` set, the Caramel
voices keep their repeatable takes.

## Pronunciations

When the voice says a word wrongly, a pronunciation rule spells it the way it
sounds: `doctl` is sent to the voice as `Doe cuttle`. Only the text sent to the
speech server changes; captions keep the written word.

Rules come from three places; a later one wins where two name the same word:

1. **Your Ratchet account.** In a Ratchet Pod, Ratchet keeps the Pod owner's
   pronunciation guide (Settings) in `/workspace/.ratchet/tts-pronunciations.json`
   and rewrites it whenever the guide is saved. The tool reads it, and a running
   studio re-makes the affected clips within a couple of seconds. Outside a
   Pod, Ratchet's two built-in rules stand in for it.
2. **The tool's own file**, `video/pronunciations.json` (ignored by git): a JSON
   list of `{"term": "...", "spoken": "..."}`. The studio's **Pronunciations**
   button edits it and shows the account's rules beside it.
3. **`@say WORD = how to say it`** in a script, for that script alone.

A clip whose spoken text changes is a new clip: a lock on the old reading does
not carry over. A clip that a rule changed shows what was sent to the voice.
Matching is Ratchet's: whole words only, case ignored, the longest term first.

## Conversations written by language models

`converse` lets two or more language models talk to each other and writes
what they say as a script. It reads a *setup file*: the `@` lines of a script
with nothing said yet, where each character also has a brain.

```
@title Tabs or spaces
@topic Whether source code should be indented with tabs or with spaces.
@set turns=3
@cast CLAUDE head=trace voice=caramel-2-male brain=claude stance="Argue for spaces."
@cast QWEN head=nixie voice=caramel-2-female brain=openai url=http://127.0.0.1:8012/v1 model=qwen4-35b-a3b stance="Argue for tabs."
```

```sh
just avatar-video converse video/examples/debate.setup.txt           # writes video/out/debate-<time>.txt
just avatar-video converse video/examples/debate.setup.txt --render  # and films it
```

| Option | Meaning |
| --- | --- |
| `--turns N` | Turns each (default 6, or the setup's `@set turns`) |
| `-o FILE` | The script to write |
| `--render` | Film the script when it is finished; the render options apply |

Extra cast options, read only by `converse`:

| Key | Meaning |
| --- | --- |
| `brain` | `claude`: Claude through the Claude Code command. `openai`: any OpenAI-compatible chat server (llama.cpp, Ollama, vLLM, a hosted API) |
| `model` | Model name (optional for `claude`) |
| `url` | For `openai`: the server's base address ending in `/v1` (default `LLM_URL`). The key, if one is needed, is `LLM_API_KEY` |
| `about` | Who this is, told to everyone, e.g. `"Qwen, an open-weights model from Alibaba"` |
| `stance` | A private brief that only this character sees. Give each side one for a debate |

`@topic` sets the subject for everyone. Without it the models choose what to
talk about.

How a conversation runs:

- The characters speak in cast order, round and round. Each model sees only its
  own side: what the others said arrives as its next message. With three or
  more, each message says who spoke.
- Every model is told the truth about the setting: who the others are, that no
  person is taking part, and that it will be watched later as a video.
- Each model chooses its own tones and pauses. Markdown, unknown tags and any
  thinking text are removed. Pauses up to a second are moved to 200, 500 or
  900 ms, and no pause is longer than three seconds.
- `claude` runs with no tools, none of your settings and an empty working
  directory. Nothing a model writes is run; it is only spoken.
- The script is written turn by turn, so an interrupted run keeps what it has.
  A turn that fails or comes back empty is tried once more.

The result is an ordinary script: edit it, add `[cut NAME]` or `[shot split]`,
and render it again. The speech you did not change comes from the cache.

## Configuration

Set these in the environment or in `video/.env` (ignored by git; the
environment wins).

| Variable | Meaning |
| --- | --- |
| `CARAMEL_URL`, `CARAMEL_API_KEY` | Caramel server and its bearer key |
| `PHONON_URL` | Phonon server, for voices that are not Caramel's |
| (none) | In a Ratchet Pod that allows speech, a voice with no server set above is spoken through Ratchet |
| `STT_URL`, `STT_API_KEY` | Transcription sidecar, e.g. `http://127.0.0.1:8091/v1` |
| `CHROME` | Browser binary (default: the first found of `chromium`, `chromium-browser`, `google-chrome`, `ratchet-chromium`) |
| `FFMPEG` | ffmpeg binary (default `ffmpeg`) |
| `LLM_URL`, `LLM_MODEL`, `LLM_API_KEY` | Defaults for `brain=openai` characters |

An address may be `ssh://[user@]host[:port]`, the form Ratchet itself accepts:
the service is bound to localhost on that host and is reached through an SSH
port forward for the length of the run. SSH must be able to connect without
asking anything.

## How it works

1. **Speech.** Each line is split where the tone changes (Caramel takes one
   tone per request) and synthesised. Pauses of 200, 500 and 900 ms stay inside
   a Caramel request; other lengths are silence added locally. Clips are cached
   in `video/.cache/`, so a second render of the same words asks for nothing.
2. **Word timing.** Neither speech server reports when words are spoken. Each
   clip is sent to the transcription sidecar, which returns the words it heard
   with times, and those are matched to the script's words. A word it misheard
   is placed between its correctly heard neighbours. If the sidecar is absent,
   or it recognised fewer than half of a clip's words, that clip's timing is
   estimated from where the audio is loud.
3. **Mouth.** The avatars are driven the way the app drives them: by loudness
   and by the balance of two frequency bands, computed here from the audio for
   every video frame.
4. **Picture.** A headless Chromium loads `video/stage/`: one frame per
   character, each running the real `avatarTV`, plus the captions. The page's
   clock, `requestAnimationFrame`, `Math.random` and CSS animations are
   replaced by a virtual clock (`stage/prelude.js`). The renderer moves that
   clock one frame at a time, takes a screenshot of each, and pipes them to
   ffmpeg with the audio. Rendering is slower than real time (roughly 7 frames
   a second with software rendering) and drops no frames.

The same script, seed and takes give the same video.

## Limits

- The avatars draw at up to 720 pixels square and are scaled up to fill a
  1080-pixel-wide picture.
- The avatars have no expressions of their own: a tone changes the voice, not
  the face.
- One character speaks at a time.
- Word alignment asks for English.

## Files

| Path | What it is |
| --- | --- |
| `cli.mjs` | The command |
| `lib/script.mjs` | Script parser |
| `lib/converse.mjs` | Conversation writer and its brains |
| `lib/tts.mjs` | Speech clients and clip cache |
| `lib/align.mjs` | Word timing: alignment and the estimate |
| `lib/timeline.mjs` | Audio track, captions, shots and mouth data |
| `lib/render.mjs` | Chromium driver and ffmpeg |
| `lib/takes.mjs` | Which reading of each clip is used |
| `lib/pronounce.mjs` | Pronunciation rules |
| `lib/studio.mjs`, `studio/` | The studio server and its page |
| `lib/tunnel.mjs` | `ssh://` addresses |
| `stage/` | The page that is filmed |
| `examples/` | Sample scripts |
