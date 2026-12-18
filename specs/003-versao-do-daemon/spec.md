# Spec 003 — Versão do daemon Docker e HTTPS pelo proxy (0.8.1)

- **Issue**: #23 (lacunas registradas na 0.8.0)
- **Branch**: `runner-0-8-1-daemon-check`
- **Versão**: 0.8.1
- **Estado**: implementada na 0.8.1 (2026-12-18).

## Por quê

Jornada: o run isola o agente numa rede interna. Pior impacto: num daemon antigo a rede interna
ainda encaminha o DNS do container aos resolvedores do host (CVE-2024-29018, moby/moby#47589;
notas do Docker Engine 26.0.0; GHSA-mq39-4gv4-mvpx), um canal de exfiltração que o desenho da 0.8.0
não cobria e que o operador não tinha como saber.

## O que muda

- `Prepare` pergunta `docker version --format {{.Server.Version}}` nas redes `none` e `allow` e,
  se for anterior a 26.0.0 ou a 25.0.5 (correção portada), acrescenta um aviso ao `Env.Warning`
  (log do operador e nota da evidência). Não recusa o run. `open` não confere. Versão ilegível ou
  pergunta sem resposta: sem aviso. 23.x e 24.x avisam (24 não teve correção; a 23.0.11 estava
  "a ser lançada" no aviso do GitHub).
- Teste Docker real de um cliente HTTPS (a toolchain Go baixando um módulo) pelo túnel CONNECT
  até `example.com`, recusado em host não listado e sem saída ao ignorar o proxy.

## Fora de escopo

- Docker rootless: não há daemon rootless nesta máquina (Docker Desktop no macOS); segue sem teste
  real, só com cliente falso.
- A CLI do Claude Code pelo proxy: o binário instalado é de macOS, não roda no container Linux, e
  uma chamada real exige credencial, que nenhum teste lê ou usa. Sem teste.
- Daemon antigo real: só a decisão e a leitura da versão são testadas.

## Constitution Check

| Princípio | Como respeita |
|---|---|
| III — evidência sempre | o aviso entra na nota da evidência `sandbox_network` |
| VII — testes | casos J7.10 em `docs/journeys.md` e `.pt-BR.md`; unidade, integração com cliente falso e com Docker real |
