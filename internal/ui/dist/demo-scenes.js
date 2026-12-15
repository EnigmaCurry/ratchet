// Ratchet demo scenes. Loaded only in demo mode (see demo.js).
//
// A scene is { id, title, description, seconds, world, play(d) }.
//
// world describes the pretend server the UI talks to:
//   pods:    [{ name, slug?, vm?, files?: {path: text}, bots: [{ name, display_name,
//             description, head?, avatar?: {ratchetTheme, chestStyle, chestIcon, title}, voice?, tts? }] }]
//   history: { "<bot>": [{user: "..."} | {bot: "...", think?} | {event, from, content}] }
//   select:  "<bot>" to open first
//
// play(d) is an async script. The director `d` offers:
//   d.wait(ms)                      pause (scaled by ?speed, honours Pause)
//   d.caption(text|"")              narration caption for help viewers
//   d.click(selector|el)            move the big cursor there and click
//   d.moveTo(selector|{x,y})        move the cursor without clicking
//   d.type(selector, text, {cps})   type into an input like a person
//   d.send(bot, text)               open the bot, type into the composer, press Send
//   d.openBot(bot)                  click the bot in the sidebar
//   d.turn(bot, [steps])            play a model turn: {think, say, text, tools:[...]}
//                                   tools: {bash, output, exit, ms} | {background, proc}
//                                          | {message: "bot", text} | {name, args, result, ms}
//   d.deliver(bot, {type, from, content})  timer_event, webhook_event, process_event, bot_message …
//   d.vm(pod, "active"|"idle_grace"|"reaped")  container state shown in the sidebar
//   d.say(bot, text)                speak a cue outside a turn
//   d.setFile(pod, path, text)      add a file to the pretend workspace
(function () {
  "use strict";
  const R = window.RatchetDemo;
  if (!R) return;

  const tomorrowAt8 = () => {
    const t = new Date();
    t.setDate(t.getDate() + 1);
    t.setHours(8, 0, 0, 0);
    return t.toISOString().replace(/\.\d+Z$/, "Z");
  };

  const pawl = {
    name: "pawl",
    display_name: "Pawl",
    description: "Hosts the demos",
    avatar: { ratchetTheme: "classic", chestStyle: "waveform", title: "PAWL" },
  };
  const gear = {
    name: "gear",
    display_name: "Gear",
    description: "Writes and reviews",
    avatar: { ratchetTheme: "cobalt", chestStyle: "icon", chestIcon: "linux", title: "GEAR" },
  };
  const scout = {
    name: "scout",
    display_name: "Scout",
    description: "Ops and monitoring",
    avatar: { ratchetTheme: "amber-crt", chestStyle: "reactor", title: "SCOUT" },
  };

  // ---------------------------------------------------------------------------
  R.register({
    id: "meet-your-bot",
    title: "Meet your bot",
    description: "Talk to a bot, watch it think, and hear its spoken summary. Every bot keeps one conversation that never resets.",
    seconds: 25,
    world: {
      select: "pawl",
      pods: [
        {
          name: "Studio",
          slug: "studio",
          bots: [pawl, gear],
          files: { "/workspace/bots/pawl/MEMORY.md": "# Pawl\n\n- The user prefers short answers.\n- Release work happens in /workspace/ratchet.\n" },
        },
      ],
      history: {
        pawl: [
          { user: "Morning. Anything I should know?" },
          { bot: "Morning. Nothing ran overnight, and your workspace is clean. I'm here when you need me." },
        ],
      },
    },
    async play(d) {
      d.caption("This is a bot. It lives in a Pod and keeps one conversation, forever.");
      await d.wait(2600);
      d.caption("You talk to it like a coworker.");
      await d.send("pawl", "What do you remember about how I like answers?");
      d.caption("It thinks, speaks a short summary out loud, and writes the full answer.");
      await d.turn("pawl", [
        {
          think: "The user asks what I remember. My pinned MEMORY.md has a note about answer style. I'll read it rather than guess.",
          tools: [{ name: "memory_update", args: { action: "read" }, result: "# Pawl\n\n- The user prefers short answers.\n- Release work happens in /workspace/ratchet.\n", ms: 700 }],
        },
        {
          think: "Two notes. Answer briefly, as the note says.",
          say: "You like short answers. I keep that in my pinned memory, so I don't forget it between conversations.",
          text: "From my pinned memory (`MEMORY.md`):\n\n- **Short answers.** You prefer them.\n- **Release work** lives in `/workspace/ratchet`.\n\nI can also search our whole history if you need something older.",
        },
      ]);
      await d.wait(1800);
      d.caption("When there is nothing to do, the bot sleeps and its container shuts down. It costs nothing while idle.");
      d.vm("studio", "idle_grace");
      await d.wait(3000);
      d.vm("studio", "reaped");
      await d.wait(2600);
      d.caption("");
    },
  });

  // ---------------------------------------------------------------------------
  R.register({
    id: "long-jobs",
    title: "Long jobs and teamwork",
    description: "A bot starts a long test run in the background, goes to sleep, wakes when it finishes, then hands follow-up work to a teammate.",
    seconds: 35,
    world: {
      select: "pawl",
      pods: [{ name: "Studio", slug: "studio", bots: [pawl, gear] }],
      history: {
        pawl: [{ user: "We're tagging 1.0 today." }, { bot: "Understood. Tell me what to check before the tag." }],
      },
    },
    async play(d) {
      d.caption("Ask for something that takes a while.");
      await d.send("pawl", "Clone the ratchet repo and run the full test suite. Then ask Gear to draft release notes.", { cps: 18 });
      d.caption("The bot works in a real Linux sandbox: shell, git, Go and whatever else it installs.");
      await d.turn("pawl", [
        {
          think: "Clone first, then run the tests in the background with notify_on_exit so I am woken when they finish instead of holding a turn open.",
          say: "Cloning the repo, then starting the tests in the background.",
          tools: [
            {
              bash: "git clone https://github.com/EnigmaCurry/ratchet /workspace/ratchet",
              output: "Cloning into '/workspace/ratchet'...\nremote: Enumerating objects: 2411, done.\nReceiving objects: 100% (2411/2411), 3.1 MiB | 9.8 MiB/s, done.\nResolving deltas: 100% (1502/1502), done.",
              ms: 1600,
            },
            { background: "cd /workspace/ratchet && go test ./...", proc: "p-7", ms: 700 },
          ],
        },
        {
          say: "The tests will take a few minutes. I'm going to sleep, and I'll be woken when they finish.",
          text: "Tests are running in the background as `p-7`. I'll report back when the process exits.",
        },
      ]);
      d.caption("The turn is over. The bot is asleep, but the job keeps running in its Pod.");
      await d.wait(3200);
      d.caption("A few minutes later, the process exits and wakes the bot.");
      await d.wait(1600);
      d.deliver("pawl", {
        type: "process_event",
        from: "process:p-7",
        content:
          "Background process p-7 (cd /workspace/ratchet && go test ./...) exited with code 0.\nLog path: /workspace/.ratchet/logs/p-7.log\nok  \tratchet/internal/actor\t4.112s\nok  \tratchet/internal/compaction\t0.381s\nok  \tratchet/internal/server\t9.870s\nok  \tratchet/internal/skills\t0.522s\nok  \tratchet/internal/store\t2.904s\nok  \tratchet/internal/ui\t0.044s",
      });
      await d.turn("pawl", [
        {
          think: "Exit code 0, every package ok. Now hand the release notes to Gear in this Pod.",
          say: "All tests pass. I'm asking Gear to draft the release notes.",
          tools: [{ message: "gear", text: "Tests are green on master. Please draft 1.0 release notes from the git log in /workspace/ratchet.", ms: 600 }],
        },
        { text: "**All packages pass** (`go test ./...`, exit 0). I've asked **Gear** for release notes; I'll pass them on when they arrive." },
      ]);
      d.caption("Bots in the same Pod can hand each other work. A hop limit stops them looping forever.");
      d.deliver("gear", {
        type: "bot_message",
        from: "pawl",
        hop: 1,
        content: "Tests are green on master. Please draft 1.0 release notes from the git log in /workspace/ratchet.",
      });
      await d.wait(600);
      await d.openBot("gear");
      await d.turn("gear", [
        {
          think: "Read the log since the first commit and group it by area.",
          tools: [
            {
              bash: "cd /workspace/ratchet && git log --oneline | wc -l",
              output: "119",
              ms: 700,
            },
          ],
        },
        {
          think: "Draft written. Hand it back to Pawl, then show the user.",
          tools: [{ message: "pawl", text: "Draft release notes are ready.", ms: 500 }],
        },
        {
          text: "## Ratchet 1.0\n\n- **Pods:** isolated workspaces, sandboxes and networks.\n- **Bots that stay on:** one lifelong conversation, timers, webhooks and background jobs.\n- **Secrets:** entered through a form the model never sees.\n- **Voice and avatars:** spoken summaries on a CRT face.\n\nI've sent this back to Pawl.",
        },
      ]);
      d.caption("");
      await d.wait(2400);
    },
  });

  // ---------------------------------------------------------------------------
  R.register({
    id: "wake-ups",
    title: "Timers and webhooks",
    description: "Bots set their own schedules and wake on webhooks. No session to keep open.",
    seconds: 30,
    world: {
      select: "scout",
      pods: [{ name: "Ops", slug: "ops", bots: [scout] }],
      history: { scout: [{ user: "You're on release watch this week." }, { bot: "Got it. I'll keep an eye on CI and the site." }] },
    },
    async play(d) {
      d.caption("Bots can schedule their own wake-ups.");
      await d.send("scout", "Check the docs site every morning at 8 and tell me if it's down.");
      await d.turn("scout", [
        {
          think: "A cron schedule fits: 0 8 * * *.",
          say: "Done. I'll check the docs site every morning at eight.",
          tools: [
            {
              name: "schedule_wake",
              args: { action: "create", cron_expr: "0 8 * * *", prompt: "Check that the docs site responds; tell the user only if it is down." },
              result: `Schedule created: id=s-3 kind=cron next_run=${tomorrowAt8()}`,
              ms: 600,
            },
          ],
        },
        { text: "Scheduled a daily check at **08:00**. I'll only message you if something is wrong." },
      ]);
      d.caption("Next morning, the timer fires and the bot wakes up on its own.");
      await d.wait(2200);
      d.deliver("scout", { type: "timer_event", from: "timer", content: "Check that the docs site responds; tell the user only if it is down." });
      await d.turn("scout", [
        {
          tools: [{ name: "web_fetch", args: { url: "https://docs.example.com/" }, result: "Fetched https://docs.example.com/ (200 OK, 14 KB)", ms: 900 }],
        },
        { text: "Docs site is up (200 OK). Nothing to report." },
      ]);
      d.caption("Webhooks wake bots too, signed with a bearer token or an HMAC like GitHub's.");
      await d.wait(1800);
      d.deliver("scout", {
        type: "webhook_event",
        from: "webhook:github",
        content: '{"action":"completed","workflow_run":{"name":"CI","conclusion":"failure","head_branch":"master"}}',
      });
      await d.turn("scout", [
        {
          think: "CI failed on master during release week. That's worth a spoken heads-up.",
          say: "Heads up: CI just failed on master.",
          text: "**CI failed on `master`.** Want me to pull the failing job's log?",
        },
      ]);
      d.caption("");
      await d.wait(2400);
    },
  });

  // ---------------------------------------------------------------------------
  R.register({
    id: "bot-tasks",
    title: "Bot tasks",
    description: "Bots delegate work to nested tasks: indented sidebar rows, lifecycle cards in the parent thread, and a dedicated task thread with a summary card.",
    seconds: 30,
    world: {
      select: "pawl",
      pods: [
        {
          name: "Studio",
          slug: "studio",
          bots: [
            {
              name: "pawl",
              display_name: "Pawl",
              description: "Hosts the demos",
              avatar: { ratchetTheme: "classic", chestStyle: "waveform", title: "PAWL" },
              tasks: [
                { id: "task-ci-flake", title: "Investigate CI flake", description: "Find why the race test flakes on CI.", status: "open" },
                {
                  id: "task-readme",
                  title: "Update README badges",
                  description: "Refresh the CI status badges.",
                  status: "closed",
                  result: "Refreshed the CI status badges in README.md.",
                },
              ],
            },
            gear,
          ],
        },
      ],
      history: {
        pawl: [
          { user: "Morning. Anything queued up?" },
          { task_event: { task_id: "task-ci-flake", task_title: "Investigate CI flake", action: "started", summary: "Find why the race test flakes on CI." } },
          {
            task_event: {
              task_id: "task-readme",
              task_title: "Update README badges",
              action: "completed",
              summary: "Refreshed the CI status badges in README.md.",
              facts: "Badges now point at the new CI provider.",
              cancelled_timers: ["s-9"],
              handed_over_procs: ["p-21"],
            },
          },
        ],
      },
    },
    async play(d) {
      d.caption("Tasks nest under their parent bot, indented in the sidebar.");
      await d.wait(2800);
      d.caption("Lifecycle events show as compact cards in the parent's timeline.");
      await d.wait(2600);
      d.caption("Clicking a task opens its own thread.");
      await d.openBot("task-ci-flake");
      await d.wait(3200);
      d.caption("Closed tasks show a summary card with a Reopen button.");
      await d.openBot("task-readme");
      await d.wait(3600);
      d.caption("");
    },
  });
})();
