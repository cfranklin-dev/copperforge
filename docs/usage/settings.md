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
