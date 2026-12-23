# Reporting security issues

Please report suspected vulnerabilities privately through OpenAI's
[Coordinated Vulnerability Disclosure Policy](https://openai.com/policies/coordinated-vulnerability-disclosure-policy).
For questions about the process, contact disclosure@openai.com. Keep
vulnerability details out of public issues, pull requests and discussions.

Include the affected commit or tag, your operating system, Go and browser
versions, the impact and sanitized reproduction steps. Remove API keys,
meeting content, participant details and network addresses from logs and
screenshots before sharing them.

## Running the demo safely

The demo has no built-in authentication or access controls. Anyone who can
reach it can join the room. For local testing bind to `127.0.0.1:3000`.
Use test data and obtain participants' consent before sharing meeting audio
with the Realtime API.
