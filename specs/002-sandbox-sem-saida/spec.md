# Spec 002 — Sandbox sem saída por padrão (0.8.0)

- **Issue**: 0.8.0 (aberta junto com esta spec; ver o número no CHANGELOG da 0.8.0)
- **Branch**: `002-sandbox-sem-saida`
- **Versão**: 0.8.0
- **Estado**: proposta. A 0.7.1 não muda a rede (issue #22).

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

SSDF 1.1: PW.1 (projetar para o risco de exfiltração), PW.5 (padrão seguro), PW.8 (testes),
RV.1 (achados registrados). ASVS 5.0 N2: V13 (configuração segura, saída de rede mínima), V15
(segredos fora de onde não são necessários). Exceção registrada: `network: open`.

## Testes (nível mais baixo que prova)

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
