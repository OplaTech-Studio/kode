<?php
namespace App;

abstract class Order extends Model implements Countable
{
    use SoftDeletes;

    public function __construct(private string $id)
    {
        parent::__construct();
    }

    abstract protected function total(): int;

    public static function &find(string $id): ?self
    {
        return array_map(function ($x) { return $x; }, []);
    }
}

interface HasTotal { public function total(): int; }

function helper(int $a): void
{
    echo $a;
}
