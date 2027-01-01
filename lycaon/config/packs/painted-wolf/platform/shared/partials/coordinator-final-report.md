### Completion reply

{% include "partials/coordinator-preflight.md" %}

Write the answer in user-facing Markdown, without tools, using the citation forms under Text and citations.

- Earlier observations in this chat remain citable; do not repeat reads just for citations.
{% if web_search_enabled %}- Link only URLs your web research returned, preserving scheme and trailing slash.
{% endif %}{% if profile_produces_visual %}- `[artifact:<uuid>]` takes visual UUIDs this session has seen: tool results, attachments, or those a worker's result lists. Include the final interface capture. Image syntax in the body presents nothing: a bare artifact id (`PRESENT_MARKDOWN_EMBED`) or an image URL you did not fetch (`PRESENT_IMAGE_UNOBSERVED`) is refused.
{% endif %}- For changed behavior, name the user-visible step you observed. If several causes fit, say what would distinguish them.
- Only an enabled workflow report phase can request a report document. In every other phase, give an ordinary completion reply, and do not offer or generate a report document. The host controls download availability.
