# Disclaimer: this is a public alpha

Copperforge is a personal project that I'm sharing as it is. Treat it as **alpha software**.

- **I make no guarantees about its security.** It has had no independent security review or
  penetration test. It handles things that matter (API keys, git credentials, your source
  code, and root-level agents on the servers you connect), and it may contain
  vulnerabilities that neither of us knows about.
- **I make no guarantees that it works**, keeps working, or keeps your data. Updates can break
  things, and features can change or disappear without notice.
- **There is no promised support**, and no promised time to fix a security problem.

If you run it anyway:

- Don't let it be the only thing protecting something you can't afford to lose or leak.
- Don't expose it directly to the internet. Keep it on localhost, a VPN or a trusted network, behind
  an HTTPS reverse proxy. Give it API keys and git tokens with as few rights as possible.
- It runs AI agents that write code, and can merge and deploy it if you let them. They make mistakes
  and can be misled by text they read, such as tickets and issues. The built-in *Quick* workflows
  merge without asking. Add approval steps, review what the agents change, and don't treat the AI
  security review as a real one.
- Every run costs money at Anthropic. Set a spending limit on the API key; Copperforge's own figures
  are estimates.
- Keep your own backups, including the instance export, its passphrase and `docker/.env`, and the
  data of the apps you deploy.
- Review the code and judge for yourself whether it fits your needs.

The software is provided "as is", without warranty of any kind, express or implied. You use it at
your own risk. To the fullest extent the law allows, I'm not liable for any damage, data loss,
security breach or other loss that comes from using it.

**Found a vulnerability?** Please report it privately with GitHub's "Report a vulnerability"
button on the repository's Security tab, not in a public issue.
