# class Comment
module Shop
  class Order < ApplicationRecord
    has_many :items

    def self.open?(id)
      find(id).open?
    end

    def total
      items.each do |i|
        i.price
      end
    end

    private def secret; end

    class << self
      def build(a = 1) = new(a)
    end

    def ==(other)
      true
    end
  end
end

def helper
  1
end
