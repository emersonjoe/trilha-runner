# Spec 002 — Sandbox sem saída por padrão (0.8.0)

- **Issue**: #23 (0.8.0); origem: auditoria da #22
- **Branch**: `runner-0-8-egress`
- **Versão**: 0.8.0
- **Estado**: implementada na 0.8.0 (2026-12-17). A 0.7.1 não mudou a rede (issue #22).

## Por quê

Jornada: o runner executa um agente (e os checks) num container Docker com código do projeto ou de
um fork. Pior impacto: código ou prompt hostil dentro do container exfiltra a credencial do
modelo, o conteúdo do worktree ou segredos de serviço para a internet, ou usa o container como
ponto de saída. Hoje cada run recebe uma rede *bridge* própria (`docker network create`,
`sandbox/sandbox.go`, ~linha 156) com saída livre; o isolamento é entre runs, não para fora.

## Evidência (lida no código em 2026-12-16)

Verificado por leitura do código; nada foi executado contra um daemon para esta spec.

1. **De onde sai a chamada ao modelo.** Depende do driver.
   - `ai` (`driver/ai.go`, `AI.Execute`): o cliente `ai.Client` vive no processo do runner, no
     host. A chamada ao modelo sai **de fora** do container. Só as ferramentas (`run_check`) passam
     pelo `Prefix` (`docker exec`).
   - `claude-code` e `exec` (`driver/exec.go`, `runArgs`): o agente é um processo **dentro** do
     container (`docker exec … claude -p -`). A chamada ao modelo sai de dentro e precisa de saída
     para o host do provedor (hoje `api.anthropic.com`; um `exec` arbitrário, qualquer um).
2. **O que `run_check` faz com rede e credenciais** (`driver/ai.go`, `runCommand` ~l.400 e
   `runSandboxedCheck`). A descrição da ferramenta promete "Network access and credentials are
   removed", mas o que existe é `safeCheckEnv()` (lista de variáveis do host, `GOPROXY=off`,
   `GOSUMDB=off`) aplicado ao processo `docker exec` **do host**. Com sandbox, esse ambiente não
   chega ao comando: ele roda com o ambiente do container (o `--env-file`), e a rede é a bridge com
   saída. Sem sandbox, `GOPROXY=off` bloqueia só o módulo Go; nada bloqueia rede. Conclusão:
   a promessa da descrição é falsa com Docker e só parcial sem ele. A 0.8.0 deve torná-la
   verdadeira (rede `--internal`) ou corrigir o texto.
3. **Credenciais dentro do container** (`runner/runner.go` ~l.332–338). `runEnv` leva
   `driver.CredentialEnv(r.AI)` (`ANTHROPIC_API_KEY` ou `CLAUDE_CODE_OAUTH_TOKEN`) ao `Prepare`,
   que as grava num `--env-file` 0600, removido no teardown. Em código de fork (`ForeignCode`) com
   driver `ai` ela **não** entra. Em run comum com driver `ai`, ela entra mesmo sem o container
   precisar dela (a chamada é do host): é exposição desnecessária, corrigível sem tocar a rede.
4. **Escopo da credencial de git** (`driver/exec.go`, `syncer/syncer.go`, `cmd/trilha-runner/worker.go`).
   O run **não recebe** credencial de git: `execEnvironment()` e o env-file não levam `GIT_*`,
   token nem helper (busca por `GIT_ASKPASS`, `extraheader`, `credential.helper`: sem ocorrência).
   O `git push --force-with-lease` roda no host, depois do run, em `syncer.PushBranch`, com a
   credencial **ambiente do operador** (chaves SSH/helper da máquina), só com `--push`, e nunca
   para código de fork (`worker.go` ~l.322). Escopo = o que o operador tem na máquina, não o que o
   run tem. **Suposto, não verificado**: dentro do container o `.git` do worktree aponta para um
   caminho do host que não está montado, então `git` dali não opera; confirmar com um daemon.
5. **Serviços** (postgres etc.) vivem na mesma rede e precisam de `network-alias`; uma rede
   `--internal` os mantém alcançáveis entre si.

## Confirmação dos achados (2026-12-17, Docker 29.7.2 local, antes de qualquer correção)

| Achado | Resultado | Como |
|---|---|---|
| 1. Rede por run é bridge com saída livre | **Confirmado** | Container `alpine:3` numa rede `network create` comum resolveu e baixou `example.com`; numa `--internal`, `SERVFAIL` no DNS e `Network unreachable` por IP. |
| 2. `run_check` promete o que não cumpre | **Confirmado** | Teste temporário: `sandbox.Docker.Prepare` + `runSandboxedCheck` com `sh -c 'echo $ANTHROPIC_API_KEY; wget …example.com'` imprimiu a chave falsa e `REACHED-INTERNET`. No host, o texto também mentia (teste de unidade falhou com o texto antigo). |
| 3. Driver `ai` injeta a credencial no container | **Confirmado** | Teste de regressão no `runner` com sandbox falso: o env entregue ao `Prepare` levava `ANTHROPIC_API_KEY=project-SECRET-0042` num run comum com driver `ai`. |
| 4. Run sem credencial de git; push no host | **Confirmado** | Busca no código (sem `GIT_ASKPASS`, `credential.helper`, token no env-file); com Docker, o `.git` do worktree aponta para `…/.git/worktrees/<n>` do host, que não existe dentro do container (`ls` falha). |

## Desenho entregue

1. `docker network create --driver macvlan --internal` em todo run; `network: open` volta à
   bridge de antes, com log e evidência. **Achado no CI (run 50060344435)**: uma bridge
   `--internal` dá ao host o endereço do gateway, e o container alcançou um listener do host em
   `172.19.0.1`; reproduzido localmente com um listener no namespace de rede do host Docker. A
   macvlan interna não tem endereço do host; os testes `TestDockerRunWithoutAllowListHasNoWayOut`
   falham com bridge e passam com macvlan. Onde macvlan não existe (Docker rootless), recurso
   para bridge interna com aviso no log e `isolation: bridge` na evidência.
2. `allow:` (lista `host` = 443, ou `host:porta`) liga um proxy de saída: container `-egress` numa
   bridge própria `-out`, conectado à rede interna com alias `trilha-egress:3128`; o agente fica só
   na rede interna e recebe `HTTP(S)_PROXY`/`http(s)_proxy` e `NO_PROXY` com os serviços.
3. O proxy (`sandbox/egress`, só biblioteca padrão) aceita CONNECT e `http://` absoluto, confere
   host:porta contra a lista, resolve o nome ele mesmo, recusa se **qualquer** endereço resolvido
   for loopback, privado, link-local (metadata), CGNAT, documentação, NAT64/6to4/Teredo ou classe
   E, e conecta no endereço conferido (sem segunda resolução). Cada decisão vira uma linha JSON.
4. DNS: o container só fala com o resolvedor embutido do Docker, que numa rede interna não
   responde nome de fora (verificado no Docker 29.7.2); quem resolve nome externo é o proxy, e só
   para destinos da lista.
5. A imagem do proxy é compilada no daemon do host a partir do código embutido no binário
   (`golang:1.26-alpine` fixado por digest → `scratch`, usuário `65534`), com tag = hash do código.
   Sem dependência nova no módulo Go.
6. `claude-code` e `exec` ganham o host do provedor (base URL, senão `api.anthropic.com:443`) na
   lista, com aviso no log. O driver `ai` não recebe credencial no container (achado 3) e o texto
   do `run_check` passa a descrever o caso real: host (rede não restrita), `none`, `allow` (lista),
   `open`.
7. Auditoria: um registro de evidência `run` (`stage: sandbox_network`) por run com `network`,
   `allow`, `allowed`, `denied`; cada negativa também no log, com destino e como liberar.

## O que o desenho não cobre

- Cliente que ignora as variáveis de proxy não sai (falha fechado), mas também não usa a lista.
- Só TCP via proxy HTTP: sem UDP, ICMP ou DNS próprio; sem inspeção TLS, limite de banda ou
  filtro por caminho.
- Exfiltração por destino permitido: um registro ou API listado que aceite upload é saída para o
  conteúdo do worktree. A lista é decisão do operador.
- O agente alcança toda porta dos serviços da mesma rede (como antes).
- No recurso de bridge interna (sem macvlan), os serviços do host que escutam em todas as
  interfaces seguem alcançáveis pelo gateway — dito no log e na evidência, não escondido.
- Docker < 26 encaminha DNS externo em rede interna (canal de exfiltração por DNS); não há
  checagem de versão do daemon.
- A transição "0.8.0 avisa, 0.9.0 nega" não foi adotada: o padrão negado vale já na 0.8.0, com
  `network: open` como saída explícita.

## Fronteiras de confiança

| Fronteira | De → para | Hoje | Na 0.8.0 |
|---|---|---|---|
| Container do agente → internet | não confiável → externo | livre | negada, salvo destinos da lista |
| Container → serviços do run | mesma rede privada | livre | igual (rede `--internal`) |
| Container → host/daemon | não confiável → host | sem socket, sem caps | igual |
| Runner (host) → provedor do modelo | confiável → externo | livre | igual; driver `ai` não depende da lista |
| Operador → remoto git | confiável → externo | `--push`, credencial ambiente | igual |

## O que muda

- `docker network create --internal`: sem rota para fora. Padrão para todo run.
- Lista de destinos por run (`sandbox: allow: "api.anthropic.com:443,proxy.golang.org:443"`),
  declarada no manifesto do agente; vazia por padrão.
- Destinos permitidos passam por um **proxy de saída** do runner (container auxiliar na rede
  interna e numa rede com saída), que só faz `CONNECT` host:porta da lista e registra cada
  tentativa negada na evidência do run. O container recebe `HTTPS_PROXY`/`HTTP_PROXY`.
- **DNS filtrado**: o container não resolve nomes fora da lista (resolvedor do proxy; `--dns` do
  container aponta para ele). Sem isso, DNS vira canal de exfiltração.
- Driver `claude-code`: a lista padrão inclui o host do provedor; o `exec` não ganha lista
  implícita.
- Correção do item 3: a credencial só vai ao container quando o driver a usa lá dentro.
- Correção do item 2: o texto de `run_check` passa a dizer a verdade.
- Opt-out explícito `sandbox: network: open` para quem precisa do comportamento atual, avisado no
  log do run e registrado na evidência.

## O que quebra para quem usa hoje

- Checks que baixam dependências (`go mod download`, `npm ci`, `pip install`, `apt`) falham até
  o operador listar os destinos ou preparar a imagem com as dependências. É o impacto principal.
- Agentes `exec` que chamam APIs próprias falham até listar o host.
- Serviços que buscam algo na internet na partida (extensões, *seed* remoto) falham.
- Imagens com `ensureImage` baixam no host pelo daemon, não pelo container: não são afetadas.
- Redes `--internal` não publicam portas ao host: ninguém depende disso hoje (não há `-p`).
- Mitigação: `network: open` por manifesto e uma versão de transição (0.8.0 avisa, padrão negado
  só na 0.9.0) é uma alternativa a decidir.

## Fora de escopo

- Inspeção de conteúdo TLS; limite de banda; filtragem por caminho HTTP.
- Mudar o que o `git push` do host usa.

## Constitution Check / SSDF / ASVS

SSDF 1.1: PW.1 (projetar para o risco de exfiltração), PW.4 (imagem de build fixada por digest,
proxy só com biblioteca padrão), PW.5 (padrão seguro: negado), PW.7/PW.8 (revisão e testes,
incluindo Docker real), RV.1 (achados registrados e confirmados), PS.2 (release com checksums
pelo workflow existente). ASVS 5.0 N2: V13 (configuração segura, saída de rede mínima; 13.2 comunicação de
backend restrita a destinos permitidos), V15 (segredos fora de onde não são necessários), V16
(registro de segurança: decisões do proxy na evidência), V1 (SSRF: nomes que resolvem para
endereços internos são recusados). Exceção registrada por run: `network: open`.

Impacto: quem roda checks que baixam dependências quebra até listar os destinos ou declarar
`network: open` (seção de migração no CHANGELOG e nos READMEs). Nenhum teste da 0.7.x mudou de
resultado (SC-004).

## Testes entregues (casos J3.5 e J7.6–J7.9 em `docs/journeys.md`)

- Regressões que falharam antes da correção: credencial do driver `ai` no container
  (`TestTheAIDriverNeverPutsTheCredentialInTheSandbox`) e texto do `run_check`
  (`TestRunCheckDescriptionPromisesOnlyWhatItDoes`).
- Unidade: argumentos do Docker (`network_test.go`), lista e proxy (`sandbox/egress`): permitido,
  negado, host com porta, IP literal, metadata, privados e loopback mesmo com nome permitido,
  mistura público+privado, IPv4 mapeado em IPv6.
- Integração com Docker real (`egress_docker_test.go`, obrigatória no CI com
  `TRILHA_REQUIRE_DOCKER=1`): sem lista nada sai (internet, host via `host.docker.internal` e
  gateway, metadata, IP literal, DNS), com controle positivo em `network: open`; com lista, só
  `example.com` passa (HTTP e CONNECT), `example.org`, host e metadata recebem 403, cliente sem
  proxy não sai, decisões no log. `TestDockerPostgresAndTeardown` prova que o serviço `db` segue
  alcançável na rede interna.
- Números (local, macOS, Docker 29.7.2, go1.25.1): `make test` e `go test -race ./...` verdes;
  `make report` 164 passaram, 0 falharam, 3 pulados (os três opt-in que gastam modelo/Ollama),
  cobertura 76,7% (piso 76,1%). `govulncheck ./...` com go1.26.12: sem vulnerabilidades.

## Testes (plano original, nível mais baixo que prova)

- Unidade/integração com `docker` falso: a linha `network create` leva `--internal`; `open` não leva.
- Unidade: o env-file não leva a credencial no driver `ai` (hoje leva; teste falha antes).
- Integração com Docker (`TRILHA_REQUIRE_DOCKER=1`): de dentro do container, conexão a um host
  fora da lista falha, a um host da lista passa pelo proxy, e a resolução de nome fora da lista
  falha; o serviço `db` segue alcançável.
- Caso novo em `docs/journeys.md` e `.pt-BR.md`.

## Aceitação

- **SC-001** Um run sem lista não alcança nenhum endereço externo, por IP nem por nome.
- **SC-002** Um run com `allow` alcança só os destinos listados; cada negativa vira evidência.
- **SC-003** O driver `ai` continua funcionando sem lista; `claude-code` funciona com a lista padrão.
- **SC-004** Nenhum teste existente da 0.7.x muda de resultado.
