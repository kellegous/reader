FROM kellegous/build:0b197271 AS build

COPY . /src

RUN cd /src && make clean ALL

FROM debian:bookworm

COPY etc/setup.sh /setup.sh

RUN /setup.sh && rm /setup.sh

COPY --from=build /src/bin/reader /app/bin/reader

CMD ["/app/bin/reader", "server", "--config-file=/data/reader.yaml", "--log.to=stderr?fmt=json"]
