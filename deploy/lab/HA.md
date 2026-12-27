# Ensaio local de alta disponibilidade das cotas

Use o [laboratório kind](README.md) com as imagens deste checkout e as duas
releases padrão instaladas por `make lab-deploy`. Mantenha a mesma instância
(`LAB_INSTANCE`, se definida). Pare cargas, clientes e encaminhamentos de
porta antes de começar. Mantenha o ingresso fechado até a restauração.
Há interrupção dos gateways e troca de época em cada mudança de backend.

Forneça o executável **etcd v3.6.5 Linux amd64** já extraído. O ensaio
confere a cópia pelo SHA-256 de [coordination/run.py](coordination/run.py)
antes de mudar as releases. O Podman rootless monta uma imagem `FROM scratch`
sem rede, só com o executável, e a carrega nos nós locais. O comando não
baixa o etcd nem usa um serviço externo.

```sh
make lab-status
LAB_ETCD_BIN=/caminho/etcd-v3.6.5-linux-amd64/etcd make lab-ha
make lab-report
```

## O que o ensaio verifica

1. Valida o cluster privado, consulta os dois gateways, espera o esvaziamento
   das filas e registra uma impressão digital de um evento anterior por gateway.
   Remove as releases de memória preservando os PVCs de auditoria.
2. Cria um único Pod etcd, um Service ClusterIP, um PVC temporário e dois
   Secrets em `curral-lab`. As portas de cliente e de pares exigem mTLS.
   A porta de pares escuta apenas no loopback do Pod. A chave da CA fica
   no diretório temporário privado do laboratório.
3. Executa `curral quota-coordinator --etcd-init` uma vez por encaminhamento
   em `127.0.0.1`. Instala a release combinada com a época retornada,
   `quota.backend=etcd`, dois coordenadores, dois gateways e `workerFence=true`.
   O Secret dos coordenadores contém `ca.pem`, `client.pem` e `client.key`.
4. Confere os dois endpoints de cotas. Reduz o StatefulSet a uma réplica,
   aguarda a saída do segundo Pod, consulta ambos os gateways, volta a duas
   réplicas e exige outro UID. Cada rodada normal executa uma consulta
   interativa e uma de lote por gateway e confere os resultados.
5. Remove o Pod etcd e mantém o PVC. Aguarda os dois coordenadores perderem
   prontidão pela sonda privada `/readyz` na porta 9538 e saírem dos endpoints
   prontos. Consulta cada Pod de gateway diretamente por TLS para exigir HTTP
   503 mesmo fora do Service. Recria o etcd com os mesmos dados e exige nova
   rodada de consultas sem reinicializar a época.
6. Remove a release combinada e os recursos temporários, reinstala o perfil
   de memória e verifica as consultas e os eventos de auditoria anteriores.
   O relatório mostra os códigos HTTP e o resultado da restauração.

Este ensaio cobre a perda de um coordenador e a indisponibilidade da única
instância etcd. A sobrevivência de um quórum etcd e a continuidade de
consultas em voo ficam fora do escopo.

## Se houver falha

O comando tenta limpar os recursos e restaurar o perfil padrão também após
uma falha. Se a release combinada ainda existir, bloqueia a reinstalação
para evitar misturar épocas. Em caso de interrupção abrupta ou falha na
limpeza, mantenha o acesso fechado e use `make lab-status` na mesma instância.
Verifique as releases, os Pods e os PVCs antes de retomar. O estado esperado
tem `curral` e `curral-quota`, dois gateways e apenas `curral-quota-0` para
cotas. Se as releases e os recursos temporários já saíram, `make lab-deploy`
restaura o padrão. Preserve os PVCs `audit-*` e o snapshot. `make lab-down`
destrói o cluster e os volumes locais.
