#ifndef QD_KEYVALUE_RUNTIME_H
#define QD_KEYVALUE_RUNTIME_H

int qdDefaultPort(void);
char *qdDefaultConfig(void);
void qdInitRuntime(void);
void qdStartServer(void);
int qdStopRequested(void);

#endif
