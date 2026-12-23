#ifndef SHAPES_H
#define SHAPES_H

#define MAX_SHAPES 16
#define AREA(w, h) ((w) * (h))

#ifdef __cplusplus
extern "C" {
#endif

struct point {
	int x, y;
};

typedef struct {
	struct point at;
} shape_t;

typedef int (*visitor)(shape_t *);

enum color { RED, GREEN };

struct point origin(void);
extern int (*on_change)(int);
int area(const shape_t *s, int scale);

static inline char *name(struct point *p)
{
	return p ? lookup(p) : 0;
}

#ifdef __cplusplus
}
#endif

#endif
