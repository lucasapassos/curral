# Gateway SQL no Kubernetes — M9 a M12

**Resultado de 27/12/2026.** O operador ampliou e reduziu o pool de lote
em um cluster Kubernetes local com dois gateways. A [matriz de carga](sql-gateway-kubernetes-results/matrix.json)
mostrou menos recusas ao acrescentar workers. Como todos os nós
compartilhavam o mesmo servidor, o aceite de capacidade física da M5/M12
permanece aberto.

O [guia Kubernetes](../deploy/kubernetes/README.md) descreve a instalação,
as credenciais, o ensaio e a recuperação. Fora do Kubernetes, o administrador
inicia a máquina e o worker, [registra o endereço e confirma a drenagem](../deploy/cluster/MANUAL.md)
antes de desligá-lo. Os scripts de escala com systemd continuam restritos
ao laboratório de regressão.

## Escopo e evidência

O laboratório usou kind com Podman sem privilégios, Kubernetes 1.37.0,
um nó de controle e dois nós de execução no mesmo Linux. A carga foi
sintética sobre um snapshot DuckDB local. As chamadas de teste usaram TLS
com encaminhamento de portas direto aos Pods. A seleção de endpoints do
Service foi verificada separadamente. O laboratório usou auditoria efêmera.

| Marco | Verificação local | Alcance |
| --- | --- | --- |
| M9 | O operador publicou as gerações 1, 2 e 3, passou de um para dois workers de lote e voltou a um. Reiniciar o contêiner do operador durante a expansão preservou o inventário. | Um único operador por gateway, dois pools exclusivos. A conta de serviço pôde alterar a escala do próprio conjunto e teve acesso negado à escala do vizinho e à leitura de Secrets. |
| M10 | Na rodada com a imagem `cluster`, o novo worker ficou elegível em 3,08 s após a decisão. Uma segunda consulta de lote terminou 5,163 s após o início do primeiro lote, ainda em execução. A consulta interativa também passou. | As réplicas ficaram em nós lógicos diferentes. As imagens já estavam presentes. O tempo exclui criação de máquinas. A demanda disparou a expansão. |
| M11 | Com limite global de uma execução, a mesma identidade recebeu 429 pelo segundo gateway e 200 após a liberação. Ao perder o único worker de lote com o agendamento suspenso, o gateway afetado saiu dos endpoints prontos e o outro respondeu 200. O primeiro voltou após a reposição. | A substituição do coordenador bloqueou os dois gateways. A prontidão e uma consulta retornaram 503 na época antiga e 200 após a troca coordenada. A recuperação das cotas exige intervenção. |
| M12 | Duas etapas de capacidade fixa, duas repetições por etapa e uma verificação de retorno à carga inicial em cada configuração. | O revisor reprovou a colocação compartilhada. Os preços de laboratório foram definidos em zero. Não há estimativa de custo real. |

A imagem final foi construída com o alvo `cluster` do Dockerfile e usada
no ensaio de reinício e na troca de época. A matriz e a retirada de um
endpoint usaram uma imagem local com o binário compilado do mesmo código
Go com Arrow. Cada instalação manteve a mesma revisão entre seus processos.

Na operação manual o gateway recusou a entrada de um worker compilado
em outra revisão. Com o binário extraído da mesma imagem, registramos um
processo nativo e um contêiner OCI via Podman, validamos os dois resultados
e retiramos ambos. A geração passou de 1 a 5 com prontidão e reservas
zeradas ao final. O Docker Engine não foi exercitado diretamente.

## Carga oferecida e respostas no prazo

Cada etapa manteve um gateway com o mesmo número de workers por classe.
Cada repetição usou janelas de três segundos a 4 consultas interativas e
1 lote por segundo, seguidas por 12 interativas e 6 lotes por segundo.
Os objetivos exigem 99% das interativas em 250 ms e 95% dos lotes em 3 s
em **cada repetição**. O denominador inclui recusas. A tabela soma as duas
repetições do patamar mais alto.

| Workers por classe | Interativas no prazo | Lotes no prazo | Recusas de lote | p95 dos lotes válidos por repetição |
| --- | --- | --- | --- | --- |
| 1 | 72/72 | 32/36 | 4 HTTP 429 | 1.196 e 1.156 ms |
| 2 | 72/72 | 36/36 | 0 | 270 e 266 ms |

O primeiro patamar passou nas duas configurações. As verificações de
retorno à carga inicial passaram em 3,33 e 3,34 s, incluindo a janela
de três segundos. Com dois workers, o último patamar também passou.
Nesse caso o retorno mede uma nova linha de base após carga bem-sucedida.
Janelas curtas com dois patamares não determinam a capacidade máxima
sustentável nem a aceleração de uma única consulta.

Para recalcular a avaliação a partir dos registros incluídos, execute
na raiz do projeto.

```sh
python3 -B deploy/kubernetes/acceptance.py docs/sql-gateway-kubernetes-results/matrix.json
```

A saída esperada tem código 1 e `load_gate_failures` contendo apenas
`shared placement`. O gerador e os dois nós usam o identificador físico
`local`. Preserve esse resultado como referência de regressão.

## Aceite em infraestrutura independente

1. Executar a [matriz de homologação](../deploy/kubernetes/ACCEPTANCE.md)
   com gerador separado, máquinas independentes, armazenamento, carga e
   preços representativos. Aumentar a duração e os patamares até saturação.
2. Medir a partida de um nó novo com o provisionador escolhido e a resposta
   quando o cluster atinge o limite. Calibrar a reserva por classe e conferir
   CPU, memória, rede, catálogo, filas e custo por mil consultas válidas.
3. Ensaiar falhas físicas e de rede durante streaming, conferir cancelamento
   e auditoria persistente ponta a ponta e medir a reversão de versão. O
   ensaio local de expansão usou uma consulta longa com resposta JSON.
   Repetir a sequência completa antes de liberar tráfego de produção.
