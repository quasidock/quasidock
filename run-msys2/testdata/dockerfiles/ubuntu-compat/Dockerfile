FROM ubuntu:24.04
WORKDIR /work
RUN printf 'alpha\nbeta\ngamma\n' > /work/words.txt && \
    awk '{print NR ":" toupper($0)}' /work/words.txt > /etc/words.out
CMD cat /etc/words.out
