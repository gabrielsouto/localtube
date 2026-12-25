# LocalTube

**Um YouTube particular para a rede de casa.** Envie vídeos do celular pelo Wi-Fi e assista em qualquer
aparelho, sem mandar nada para a internet.

O LocalTube é um único programa (Go, com o site embutido) mais o [FFmpeg](https://ffmpeg.org). Ele
guarda os arquivos originais intactos e gera uma cópia que toca em qualquer navegador, inclusive vídeos
HDR e Dolby Vision do iPhone.

[English](README.md)

![Página inicial](docs/screenshots/home-light-pt.jpg)

![No celular](docs/screenshots/phones.jpg)

## Recursos

- **Um canal para cada pessoa**: cada um da casa entra com a própria conta e envia para o seu canal, com
  nome, @identificador, foto, banner e descrição. Os vídeos de todos os canais aparecem juntos no início,
  e cada canal tem a sua página. Só o dono do canal (ou um administrador) edita ou apaga os vídeos dele.
- **Envio retomável** pelo navegador (protocolo [tus](https://tus.io)): se o Wi-Fi cair, a tela bloquear
  ou a página recarregar, o envio continua do último byte, até a partir de outro aparelho. Vídeos
  repetidos são detectados e o envio pode ser cancelado.
- **Atalho do iPhone**: mande vídeos direto do Compartilhar da Fotos, com o arquivo original HEVC/HDR,
  sem deixar o Safari aberto. Cada canal tem a sua chave, então o vídeo cai no canal certo. O app mostra
  o passo a passo.
- **Conversão automática** para MP4 H.264 (até 1080p), que toca em qualquer lugar. HDR (HLG, Dolby
  Vision, HDR10) vira SDR com cores naturais. Vídeos já compatíveis são só reempacotados. Data de
  gravação, rotação e áudio são preservados.
- **Intel Quick Sync**: com GPU Intel, a conversão roda nela (2 a 3 vezes mais rápida em vídeos SDR, bem
  menos CPU), voltando sozinha para o processador se algo falhar.
- **Interface no estilo do YouTube**: grade com filtros por ano e HDR, busca, página do vídeo com "A
  seguir", "Gostei" (um por conta, sem "Não gostei"), comentários (que também podem ser curtidos), continua de onde parou, tema claro e escuro, layout
  de celular, instalável como app.
- **Lives** com a câmera do celular, direto do Safari, sem app: todo mundo da rede assiste com uns 4
  segundos de atraso e comenta. Quando a live termina, vira vídeo no mesmo link.
- **Assista o original** em qualidade máxima em aparelhos que tocam HEVC (iPhone, Mac), ou baixe.
- **Lixeira**: vídeos excluídos podem ser restaurados; só "Apagar de vez" remove os arquivos.
- **Inglês e português**, escolhido pelo navegador ou fixo na configuração.
- **Particular por padrão**: só responde na rede local; você decide quem cria canais e se é preciso
  entrar para assistir; senha geral opcional.
- **Um executável**, sem servidor de banco de dados: SQLite, sem CGO. Roda em Windows, Linux e macOS, ou
  no Docker.

## Começar

### Requisitos

- **FFmpeg** com `ffprobe`, `libx264` e `zscale` (para HDR). As versões comuns têm:
  `winget install Gyan.FFmpeg` no Windows, `brew install ffmpeg` no macOS, `apt install ffmpeg` no
  Debian/Ubuntu. Se não estiver no PATH, informe `LOCALTUBE_FFMPEG` e `LOCALTUBE_FFPROBE`.

### Executável

Baixe um executável nas [releases](https://github.com/gabrielsouto/localtube/releases) ou compile
(Go 1.26 ou mais novo):

```sh
go install github.com/gabrielsouto/localtube@latest
localtube
```

Abra http://localhost:8090. No celular, conectado no mesmo Wi-Fi, use o endereço que aparece no menu
lateral em "Abrir no celular" (por exemplo `https://localtube.local:8443/`). Veja
[Endereço fixo](#endereço-fixo) para tirar também a porta.

No Windows, permita o LocalTube no firewall quando ele perguntar, senão o celular não consegue abrir.

Tudo fica em `./data`: o banco `localtube.db`, os vídeos em `media/` (originais, cópias para navegador e
miniaturas) e os logs em `logs/`.

### Docker

```sh
docker compose up -d --build
```

Veja o [docker-compose.yml](docker-compose.yml). O contêiner não enxerga o endereço do computador na
rede, então informe `LOCALTUBE_PUBLIC_URL` (por exemplo `http://192.168.0.10:8090`) para o celular ver o
endereço certo. No Linux, crie a pasta `data` antes de subir (`mkdir data`), para ela pertencer ao seu
usuário (o contêiner roda como uid 1000). Dentro do contêiner o Quick Sync não é usado.

## Configuração

Cada opção pode vir (a última vale) do padrão, de um arquivo de configuração, de uma variável de
ambiente e, para as mais comuns, da linha de comando (`localtube serve -h`).

O arquivo é o `localtube.conf` na pasta atual ou na pasta de dados (ou `-config <arquivo>`), com linhas
`nome = valor`. `localtube config` imprime um exemplo completo com todas as opções, também em
[localtube.example.conf](localtube.example.conf). A tabela com todas as opções está no
[README em inglês](README.md#configuration). As mais usadas:

| Opção | Variável | Padrão | Para quê |
|---|---|---|---|
| `addr` | `LOCALTUBE_ADDR` | `:8090` | Endereço e porta do servidor. |
| `https_addr` | `LOCALTUBE_HTTPS_ADDR` | `:8443` | Segundo endereço, com HTTPS, necessário para fazer live pelo celular (`off` = desligado). |
| `local_name` | `LOCALTUBE_LOCAL_NAME` | `localtube` | Nome anunciado na rede de casa: `localtube` = `localtube.local` (`off` = desligado). |
| `http_redirect` | `LOCALTUBE_HTTP_REDIRECT` | `false` | Responde também na porta 80 da rede de casa e leva ao endereço HTTPS. |
| `data` | `LOCALTUBE_DATA` | `data` | Pasta do banco, dos logs e, por padrão, dos vídeos. |
| `media` | `LOCALTUBE_MEDIA` | | Pasta dos vídeos (ex.: outro disco). |
| `lang` | `LOCALTUBE_LANG` | `auto` | Idioma: `auto` (do navegador), `en` ou `pt-BR`. |
| `tz` | `LOCALTUBE_TZ` | do sistema | Fuso horário, ex.: `America/Sao_Paulo`. |
| `encoder` | `LOCALTUBE_ENCODER` | `auto` | `auto` usa o Intel Quick Sync quando houver; `libx264` só o processador. |
| `max_upload_gb` | `LOCALTUBE_MAX_UPLOAD_GB` | `0` | Maior vídeo aceito, em GB (0 = sem limite). |
| `password` | `LOCALTUBE_PASSWORD` | | Senha de acesso (vazia = sem login). |
| `public_url` | `LOCALTUBE_PUBLIC_URL` | | Endereço mostrado para o celular (Docker, proxy). |
| `lan_only` | `LOCALTUBE_LAN_ONLY` | `true` | Responder só a nomes da rede local. |
| `shortcut` | `LOCALTUBE_SHORTCUT` | `true` | Liga o Atalho do iPhone. |
| `signup` | `LOCALTUBE_SIGNUP` | `open` | Quem cria canais: `open` (qualquer pessoa da rede) ou `admin` (só administradores). |
| `guest_access` | `LOCALTUBE_GUEST_ACCESS` | `true` | Visitantes sem login podem assistir (`false` = precisa entrar para assistir). |

## Canais e contas

Cada conta é um canal. Assistir não exige conta (a não ser com `guest_access = false`), mas enviar sim:
o botão **Enviar** pede para entrar com o @identificador e a senha.

- **O primeiro canal** é criado na primeira visita à página de cadastro (`/signup`, ou qualquer página
  que precise de conta). Ele vira o **administrador** e recebe todos os vídeos que já estavam na
  biblioteca, então quem atualiza de uma versão sem canais não perde nada.
- **Mais canais**: com `signup = open` (o padrão) qualquer pessoa da rede cria um canal em `/signup`.
  Com `signup = admin`, só administradores criam, na página **Contas**, e passam a senha para a pessoa.
- **Permissões**: cada pessoa edita, apaga e restaura só os vídeos do próprio canal, e vê só a própria
  lixeira e fila de conversão. Administradores podem tudo, definem uma nova senha para quem esqueceu e
  tornam outros canais administradores.
- **Personalizar canal** (`/settings`): nome, @identificador, descrição, foto e banner (qualquer foto; é
  recortada e convertida para JPEG pelo FFmpeg) e a senha. Trocar a senha desconecta os outros aparelhos.
- As sessões duram um ano e ficam no banco (só um hash do cookie). As senhas são guardadas como hash
  PBKDF2-SHA256.

## Como funciona

1. **Envio.** O navegador manda o vídeo em partes pelo protocolo tus. Antes de cada arquivo, o LocalTube
   confere se ele já está na biblioteca (mesmo nome e tamanho) e se há um envio inacabado dele, para
   continuar. Um vigia recomeça partes que travam (o Safari do iPhone pode deixar uma conexão pendurada
   ao ir para segundo plano).
2. **Original guardado.** O arquivo chega intacto em `media/originals/`.
3. **Conversão.** Um conversor dentro do programa converte um vídeo por vez para `media/web/` e gera a
   miniatura em `media/thumbs/`, com prioridade baixa para o computador continuar respondendo bem.
   - Vídeo H.264 SDR até 1080p é só reempacotado, sem perder qualidade.
   - HDR (HLG, Dolby Vision, PQ) é convertido para SDR BT.709 com a curva Mobius, que mantém pele e céu
     parecidos com o original.
   - Com Quick Sync, vídeo SDR é decodificado, reduzido e codificado na GPU. HDR é decodificado e
     reduzido na GPU, e as cores passam por um LUT 3D que o FFmpeg gera a partir do caminho por
     processador, então a imagem fica igual. Se a GPU falhar com um vídeo, ele é refeito pelo processador.
4. **Assistir.** A página do vídeo toca a cópia H.264 com avanço e retrocesso (HTTP Range). Os cards e a
   página do vídeo se atualizam sozinhos durante a conversão.

## Atalho do iPhone

O Safari pausa o envio quando sai da tela. Para mandar vídeos direto da Fotos, com o arquivo original,
monte o Atalho descrito na página **Atalho do iPhone** do LocalTube (`/shortcut`). Ele faz
`PUT /api/shortcut` com o vídeo inteiro no corpo e os cabeçalhos `X-LocalTube-Key` (mostrado na página)
e, opcionalmente, `X-Filename`.

A chave é de um canal: cada pessoa vê a sua na página do Atalho e pode trocá-la ali (**Nova chave**).
Atalhos montados antes dos canais continuam funcionando com a chave antiga; os vídeos deles vão para o
canal do primeiro administrador.

## Endereço fixo

O LocalTube anuncia o nome `localtube.local` na rede de casa (mDNS), e ele acompanha o computador quando o
IP muda. iPhone, iPad, Mac e Windows entendem esse nome sem configurar nada. Para abrir sem porta, em
`https://localtube.local/`, use `https_addr = :443`, se nenhum outro programa usar a porta 443. Com
`http_redirect = true`, basta digitar `localtube.local`: a porta 80 leva ao endereço HTTPS. No Linux,
portas abaixo de 1024 pedem permissão extra.

O nome de uma palavra só, `https://localtube/`, já está no certificado, mas quem precisa encontrá-lo é o DNS
da rede: crie no roteador um registro `localtube` para o IP do computador, com IP reservado. Em um
computador só, basta uma linha no arquivo hosts.

No Docker o anúncio não chega à rede de casa, então use o IP do computador.

## Lives

No celular, toque em **+** e em **Transmitir ao vivo**, dê um título, abra a câmera e toque no botão
vermelho. A live aparece em primeiro lugar no início, com o selo AO VIVO. Dá para trocar de câmera,
desligar o microfone, girar o celular e ler os comentários por cima da imagem. Ao encerrar, a gravação
entra no seu canal, com o mesmo link, os "Gostei" e os comentários.

- **HTTPS.** O celular só libera a câmera em páginas seguras, então o LocalTube também responde em
  `https://localtube.local:8443` (`https_addr`), com um certificado feito pelo seu próprio computador. O
  Safari mostra um aviso na primeira vez (**Mostrar Detalhes › visitar este site**); a página da live
  também explica como instalar o certificado, para o aviso não aparecer mais. A autoridade local fica em
  `data/tls/` e só vale para endereços de rede de casa. Libere a porta 8443 no firewall do computador.
- **Deixe o Safari na tela.** O iPhone para a câmera quando o Safari vai para segundo plano ou a tela
  bloqueia (o LocalTube mantém a tela acesa). Ao voltar, a live continua; depois de 2 minutos sem
  notícia do celular ela termina sozinha e a gravação é salva.
- **Queda de Wi-Fi** não perde nada enquanto a página está aberta: o celular continua gravando e manda o
  que falta quando a conexão volta.
- **Codificação** no Intel Quick Sync (até 1080p) ou no processador (720p). A gravação salva mantém a
  qualidade enviada pelo celular.

## Comandos

```sh
localtube                            # inicia (o mesmo que "localtube serve")
localtube serve -addr :9000 -lang pt-BR
localtube import ~/Videos/Viagem     # importa uma pasta (copia; -move move os arquivos)
localtube import -channel @ana ~/Videos/Ana   # para um canal (padrão: o primeiro administrador)
localtube config > localtube.conf    # arquivo de configuração com todas as opções
localtube version
```

## Segurança

O LocalTube foi feito para a rede de casa. Por padrão ele só responde a nomes da rede local (localhost,
IPs privados, nomes `.local`) e recusa formulários vindos de outros sites. Quem estiver no seu Wi-Fi e
souber o endereço consegue assistir; enviar, editar e apagar exigem um canal logado, e com
`signup = open` qualquer pessoa da rede cria um. Para mais controle, use `signup = admin` (só
administradores criam canais) e `guest_access = false` (precisa entrar para assistir). Use
`LOCALTUBE_PASSWORD` para colocar também o site inteiro atrás de uma senha geral (o Atalho do iPhone
continua usando a chave própria). Para abrir na internet, use um proxy reverso com HTTPS,
`LOCALTUBE_ALLOWED_HOSTS`, `signup = admin` e `guest_access = false`.

## Desenvolvimento

Veja a seção [Development](README.md#development) do README em inglês.

## Licença

[MIT](LICENSE)
