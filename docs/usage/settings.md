# Settings and the API key

Connect Copperforge to the Anthropic API and choose the instance-wide defaults.

## API key and models

**Settings** shows where the Anthropic API key comes from:

- **from environment**: `ANTHROPIC_API_KEY` in `docker/.env` (recommended)
- **stored in database**: entered on this page, kept in the SQLite volume, never displayed again
- **not configured**: runs will fail until a key is added

*Test connection & refresh models* calls the Models API, which uses no tokens. It confirms the key works and refreshes the model list and the effort levels each model supports.

Also on this page:

- **Default model for new agents** (`claude-opus-5-5` out of the box).
- **Server-side refusal fallbacks**: if a safety classifier declines a request, the API re-serves it on a suitable fallback model within the same call. Copperforge sends this only to models that support it; the run page shows when a fallback model answered.
- **API balance**: Anthropic has no endpoint that tells a normal API key how much credit is left, so Copperforge estimates it. Enter your current credit balance from the Anthropic Console; the navigation bar then shows it minus the list-price cost of every workflow step and chat reply recorded from that moment (uncached input, cache reads, cache writes and output priced separately; batch steps at half price). The figure is cached for 30 seconds. Models without a known price are listed and marked with `*` rather than counted as free. Spend from other apps or keys on the same account, repository analyses (whose usage is not stored) and credits or discounts are not seen, so re-enter the Console figure now and then. Leave the field blank to turn tracking off. Portal users never see it.

## Tech preferences

Without any setting, agents build new apps with Copperforge's default stack (Python with FastAPI, SQLite, HTMX and one small stylesheet). **Settings → Tech preferences** says what you want instead: language, framework, database, CSS and design, folder layout, dependencies, tests and tooling, and anything else agents should know. Fill in only what you care about; a blank field keeps Copperforge's default.

A project can replace single fields under **Tech preferences** on its edit page. A field left blank there uses the one from Settings, shown in grey.

- **New code only.** The preferences apply to new apps and new, self-contained parts. Code that exists keeps its language, framework, styling and layout, and agents don't migrate it unless a task asks for that.
- **What wins.** An explicit request in a task, or the project's context, wins over the preferences. The rules on Docker, deployments, security and secrets always apply.
- **Who gets them.** Workflow steps, chats about a project and the new-project wizard's planner, from their next model call on. They are sent with every such call, so keep them short, and never put secrets in them.
